package media

import (
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"myguo/internal/hgapi"
)

const progressiveStreamTimeout = 10 * time.Minute
const maxMediaStderrTail = 16 << 10

type mediaStderrTail struct {
	mu   sync.Mutex
	data []byte
}

func (tail *mediaStderrTail) Write(p []byte) (int, error) {
	tail.mu.Lock()
	defer tail.mu.Unlock()
	if len(p) >= maxMediaStderrTail {
		tail.data = append(tail.data[:0], p[len(p)-maxMediaStderrTail:]...)
		return len(p), nil
	}
	if excess := len(tail.data) + len(p) - maxMediaStderrTail; excess > 0 {
		copy(tail.data, tail.data[excess:])
		tail.data = tail.data[:len(tail.data)-excess]
	}
	tail.data = append(tail.data, p...)
	return len(p), nil
}

func (tail *mediaStderrTail) String() string {
	tail.mu.Lock()
	defer tail.mu.Unlock()
	return string(tail.data)
}

type progressiveStream struct {
	key       string
	seriesID  string
	episodeID string
	number    int
	quality   string
	tempPath  string
	finalPath string
	file      *os.File
	command   *exec.Cmd
	cancel    context.CancelFunc
	startedAt time.Time
	// rendererOwned is true for streams opened by a video element rather than
	// a background full-file prefetch.
	rendererOwned bool

	mu        sync.Mutex
	written   int64
	done      bool
	err       error
	waiters   map[chan struct{}]struct{}
	readers   int
	finalized bool

	// Written by the stream goroutine before finish() reads it.
	stderrTail string
}

func (stream *progressiveStream) retainReader() {
	stream.mu.Lock()
	stream.readers++
	stream.mu.Unlock()
}

func (stream *progressiveStream) releaseReader() {
	stream.mu.Lock()
	stream.readers--
	canFinalize := stream.done && stream.err == nil && stream.readers <= 0
	stream.mu.Unlock()
	if canFinalize {
		stream.finalize()
	}
}

func (stream *progressiveStream) hasRequestReader() bool {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	return stream.readers > 1
}

func (stream *progressiveStream) append(chunk []byte) error {
	stream.mu.Lock()
	defer stream.mu.Unlock()

	if stream.done {
		return stream.err
	}
	if len(chunk) == 0 {
		return nil
	}
	if _, err := stream.file.Write(chunk); err != nil {
		stream.done = true
		stream.err = err
		return err
	}
	stream.written += int64(len(chunk))
	stream.notifyWaitersLocked()
	return nil
}

func (stream *progressiveStream) snapshot() (written int64, done bool, err error) {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	return stream.written, stream.done, stream.err
}

func (stream *progressiveStream) waitUntilContext(offset int64, ctx context.Context) error {
	for {
		stream.mu.Lock()
		if stream.written > offset || stream.done {
			stream.mu.Unlock()
			return nil
		}
		notify := make(chan struct{}, 1)
		if stream.waiters == nil {
			stream.waiters = make(map[chan struct{}]struct{})
		}
		stream.waiters[notify] = struct{}{}
		stream.mu.Unlock()

		select {
		case <-ctx.Done():
			stream.mu.Lock()
			delete(stream.waiters, notify)
			stream.mu.Unlock()
			return ctx.Err()
		case <-notify:
		}
	}
}

func (stream *progressiveStream) notifyWaitersLocked() {
	for waiter := range stream.waiters {
		close(waiter)
		delete(stream.waiters, waiter)
	}
}

func (ms *MediaServer) startProgressiveStream(seriesID, episodeID string, number int, quality, finalPath string) (*progressiveStream, error) {
	root, taskDone, err := ms.tasks.Acquire()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(root, progressiveStreamTimeout)
	async := false
	defer func() {
		if !async {
			cancel()
			taskDone()
		}
	}()
	key := PrefetchTaskKey(PrefetchTask{EpisodeID: episodeID, Quality: quality})

	ms.progressiveMu.Lock()
	if stream, active := ms.progressiveStreams[key]; active {
		ms.progressiveMu.Unlock()
		return stream, nil
	}
	if ms.progressiveStreams == nil {
		ms.progressiveStreams = make(map[string]*progressiveStream)
	}
	ms.progressiveMu.Unlock()

	pb, err := ms.resolvePlayback(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	source, err := selectVideoStream(pb, quality)
	if err != nil {
		return nil, err
	}
	keyHex := ""
	if pb.Protected {
		contentKey, keyErr := hgapi.ContentKey(pb)
		if keyErr != nil {
			return nil, fmt.Errorf("failed to extract CENC key: %w", keyErr)
		}
		keyHex = contentKey.Hex
	}

	ffmpegPath, err := ffmpegCommand()
	if err != nil {
		return nil, err
	}
	ms.triggerCacheEviction()
	if !hasFreeDiskSpace(filepath.Dir(finalPath), MinFreeCacheDiskBytes) {
		return nil, fmt.Errorf("insufficient disk space for progressive media")
	}

	select {
	case downloadSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ms.progressiveMu.Lock()
	if stream, active := ms.progressiveStreams[key]; active {
		ms.progressiveMu.Unlock()
		<-downloadSem
		return stream, nil
	}
	if fileExists(finalPath) {
		ms.progressiveMu.Unlock()
		<-downloadSem
		return nil, os.ErrExist
	}

	tempPath := filepath.Join(filepath.Dir(finalPath), "tmp_stream_"+filepath.Base(finalPath))
	file, err := os.Create(tempPath)
	if err != nil {
		ms.progressiveMu.Unlock()
		<-downloadSem
		return nil, err
	}

	command := mediaCommand(ctx, ffmpegPath, ffmpegProgressiveArgs(source.URL, pb.AudioURL, keyHex, transcodeHEVCForCurrentPlatform(source.Codec))...)
	var stderrBuf mediaStderrTail
	command.Stderr = &stderrBuf
	stdout, err := command.StdoutPipe()
	if err != nil {
		cancel()
		_ = file.Close()
		_ = os.Remove(tempPath)
		ms.progressiveMu.Unlock()
		<-downloadSem
		return nil, err
	}
	if err := command.Start(); err != nil {
		cancel()
		_ = file.Close()
		_ = os.Remove(tempPath)
		ms.progressiveMu.Unlock()
		<-downloadSem
		return nil, err
	}

	stream := &progressiveStream{
		key:       key,
		seriesID:  seriesID,
		episodeID: episodeID,
		number:    number,
		quality:   quality,
		tempPath:  tempPath,
		finalPath: finalPath,
		file:      file,
		command:   command,
		cancel:    cancel,
		startedAt: time.Now(),
		// This path is reached only from a renderer media request.
		rendererOwned: true,
	}
	stream.retainReader()
	ms.progressiveStreams[key] = stream
	ms.progressiveMu.Unlock()
	ms.progressiveStarts.Add(1)

	async = true
	go func() {
		defer taskDone()
		ms.runProgressiveStream(ctx, stream, stdout, &stderrBuf)
	}()
	return stream, nil
}

func (ms *MediaServer) runProgressiveStream(ctx context.Context, stream *progressiveStream, stdout io.ReadCloser, stderrBuf *mediaStderrTail) {
	defer stream.cancel()
	defer func() { <-downloadSem }()

	buffer := make([]byte, 64*1024)
	for {
		read, readErr := stdout.Read(buffer)
		if read > 0 {
			ms.observeMediaBytes(read)
			if err := stream.append(buffer[:read]); err != nil {
				ms.observeMediaFailure()
				_ = stream.command.Process.Kill()
				_ = stdout.Close()
				waitErr := stream.command.Wait()
				stream.stderrTail = strings.TrimSpace(stderrBuf.String())
				stream.finish(waitErr)
				ms.rememberProgressiveStream(stream)
				break
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				ms.observeMediaFailure()
			} else {
				ms.flushMediaNetworkSample()
			}
			_ = stdout.Close()
			waitErr := stream.command.Wait()
			if waitErr != nil && ctx.Err() == nil {
				ms.observeMediaFailure()
			}
			stream.stderrTail = strings.TrimSpace(stderrBuf.String())
			stream.finish(waitErr)
			ms.rememberProgressiveStream(stream)
			break
		}
	}

	ms.progressiveMu.Lock()
	if ms.progressiveStreams[stream.key] == stream {
		delete(ms.progressiveStreams, stream.key)
	}
	ms.progressiveMu.Unlock()
	stream.releaseReader()
}

func (ms *MediaServer) rememberProgressiveStream(stream *progressiveStream) {
	_, _, streamErr := stream.snapshot()
	if streamErr != nil {
		return
	}
	ms.rememberCachedEpisode(stream.seriesID, stream.episodeID, stream.number, stream.quality)
}

func (stream *progressiveStream) finish(commandErr error) {
	written, _, _ := stream.snapshot()
	finalErr := commandErr
	if finalErr == nil && written <= 1024 {
		finalErr = fmt.Errorf("progressive stream produced %d bytes", written)
	}

	stream.mu.Lock()
	stream.done = true
	stream.err = finalErr
	stream.notifyWaitersLocked()
	stream.mu.Unlock()
	_ = stream.file.Close()
	if finalErr == nil {
		// Publish the completed file even while a slow MSE reader is consuming
		// earlier fragments. A second request must reuse it instead of starting
		// another writer against the same temporary path.
		stream.finalize()
	}
	if finalErr != nil && finalErr != context.Canceled {
		tail := ""
		if stream.stderrTail != "" {
			tail = ": " + stream.stderrTail
		}
		log.Printf("[progressive stream] failed for %s: %v%s", stream.key, finalErr, tail)
		_ = os.Remove(stream.tempPath)
	}
}

func (stream *progressiveStream) finalize() {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.finalized || !stream.done || stream.err != nil || stream.finalPath == "" {
		return
	}
	if err := os.Rename(stream.tempPath, stream.finalPath); err != nil {
		stream.err = err
		log.Printf("[progressive stream] finalize failed for %s: %v", stream.key, err)
		_ = os.Remove(stream.tempPath)
		return
	}
	stream.finalized = true
}

func ffmpegProgressiveArgs(streamURL, audioURL, keyHex string, transcodeHEVC bool) []string {
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-nostdin"}
	videoInput := true
	input := func(mediaURL string) {
		args = append(args, "-probesize", "131072", "-analyzeduration", "1000000", "-rw_timeout", "15000000")
		if keyHex != "" {
			args = append(args, "-decryption_key", keyHex)
		}
		if transcodeHEVC && videoInput {
			args = append(args, "-hwaccel", "auto")
		}
		args = append(args, "-i", mediaURL)
		videoInput = false
	}
	input(streamURL)
	if audioURL = strings.TrimSpace(audioURL); audioURL != "" {
		input(audioURL)
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	}
	if transcodeHEVC {
		args = appendHEVCCompatibilityTranscodeArgs(args)
	} else {
		args = append(args, "-c", "copy")
	}
	return append(args,
		"-max_interleave_delta", "1000000",
		"-flush_packets", "1",
		"-f", "mp4",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-frag_duration", "1000000",
		"pipe:1",
	)
}

type httpByteRange struct {
	start    int64
	end      int64
	hasEnd   bool
	fullSize bool
}

func parseHTTPByteRange(header string, fileSize int64, growing bool) (httpByteRange, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return httpByteRange{start: 0, fullSize: true}, true
	}
	if !strings.HasPrefix(header, "bytes=") || strings.Contains(header, ",") {
		return httpByteRange{}, false
	}
	parts := strings.SplitN(strings.TrimPrefix(header, "bytes="), "-", 2)
	if len(parts) != 2 {
		return httpByteRange{}, false
	}

	if strings.TrimSpace(parts[0]) == "" {
		length, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || length <= 0 || fileSize <= 0 || growing {
			return httpByteRange{}, false
		}
		if length > fileSize {
			length = fileSize
		}
		return httpByteRange{start: fileSize - length, end: fileSize - 1, hasEnd: true}, true
	}

	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || (start >= fileSize && !growing) {
		return httpByteRange{}, false
	}
	if strings.TrimSpace(parts[1]) == "" {
		if !growing {
			return httpByteRange{start: start, end: fileSize - 1, hasEnd: true}, true
		}
		return httpByteRange{start: start, fullSize: true}, true
	}
	end, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || end < start {
		return httpByteRange{}, false
	}
	if !growing && end >= fileSize {
		end = fileSize - 1
	}
	return httpByteRange{start: start, end: end, hasEnd: true}, true
}

func (ms *MediaServer) serveProgressiveVideo(w http.ResponseWriter, r *http.Request, seriesID, episodeID string, number int, quality, finalPath string) {
	if fileExists(finalPath) {
		ms.progressiveHits.Add(1)
		ms.serveEpisodeFile(w, r, finalPath)
		return
	}

	releaseFinalPin := ms.pinCacheFile(finalPath)
	defer releaseFinalPin()
	stream, err := ms.startProgressiveStream(seriesID, episodeID, number, quality, finalPath)
	if err != nil {
		if err == os.ErrExist {
			ms.serveEpisodeFile(w, r, finalPath)
			return
		}
		log.Printf("[progressive stream] start failed for %s/%s: %v", episodeID, quality, err)
		http.Error(w, "progressive media is unavailable", http.StatusServiceUnavailable)
		return
	}

	stream.retainReader()
	defer stream.releaseReader()

	// A suffix is relative to the final representation, not the current write
	// offset. It must wait for EOF; ordinary forward requests still stream.
	if strings.HasPrefix(strings.TrimSpace(r.Header.Get("Range")), "bytes=-") {
		if err := stream.waitUntilContext(math.MaxInt64, r.Context()); err != nil {
			return
		}
	}
	fileSize, done, streamErr := stream.snapshot()
	if done && fileSize <= 1024 {
		http.Error(w, "progressive media ended early", http.StatusServiceUnavailable)
		return
	}
	if done {
		if streamErr != nil {
			http.Error(w, "progressive media ended early", http.StatusServiceUnavailable)
			return
		}
		file, err := openProgressiveFile(stream)
		if err != nil {
			http.Error(w, "progressive media is unavailable", http.StatusServiceUnavailable)
			return
		}
		defer file.Close()
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Feed-Stream", "progressive")
		http.ServeContent(w, r, "video.mp4", time.Time{}, file)
		return
	}

	byteRange, valid := parseHTTPByteRange(r.Header.Get("Range"), fileSize, !done)
	if !valid {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", fileSize))
		http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Feed-Stream", "progressive")

	if byteRange.hasEnd || byteRange.start > 0 {
		// Only promise published bytes. A future range waits for its first byte
		// and a range extending beyond the current prefix is shortened, avoiding
		// a Content-Length that cannot be fulfilled if conversion ends earlier.
		if err := stream.waitUntilContext(byteRange.start, r.Context()); err != nil {
			return
		}
		fileSize, done, _ = stream.snapshot()
		if byteRange.start >= fileSize {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", fileSize))
			http.Error(w, "requested range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if !byteRange.hasEnd || byteRange.end >= fileSize {
			byteRange.end = fileSize - 1
		}
		total := "*"
		if done {
			total = strconv.FormatInt(fileSize, 10)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", byteRange.start, byteRange.end, total))
		length := byteRange.end - byteRange.start + 1
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
		if r.Method != http.MethodHead {
			_ = copyProgressiveRange(w, r, stream, byteRange.start, byteRange.end)
		}
		return
	}

	// An open request from zero may ignore Range and return the entire growing
	// representation with 200 and chunked transfer; a nonzero offset never does.
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if err := copyProgressiveRange(w, r, stream, 0, -1); err != nil {
			// An interrupted conversion must fail the fetch body. A normal
			// chunked EOF would advertise a truncated MP4 as complete to MSE.
			panic(http.ErrAbortHandler)
		}
	}
}

func openProgressiveFile(stream *progressiveStream) (*os.File, error) {
	file, err := os.Open(stream.tempPath)
	if os.IsNotExist(err) && stream.finalPath != "" {
		return os.Open(stream.finalPath)
	}
	return file, err
}

func copyProgressiveRange(w io.Writer, request *http.Request, stream *progressiveStream, start, end int64) error {
	offset := start
	for {
		written, done, streamErr := stream.snapshot()
		if written <= offset && !done {
			if err := stream.waitUntilContext(offset, request.Context()); err != nil {
				return err
			}
			continue
		}
		if streamErr != nil && written <= offset {
			return streamErr
		}
		if written > offset {
			available := written - offset
			if end >= 0 && available > end-offset+1 {
				available = end - offset + 1
			}
			file, err := openProgressiveFile(stream)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(w, io.NewSectionReader(file, offset, available))
			_ = file.Close()
			if copyErr != nil {
				return copyErr
			}
			offset += available
		}
		if end >= 0 && offset > end {
			return nil
		}
		if done {
			return streamErr
		}
		if flusher, canFlush := w.(http.Flusher); canFlush {
			flusher.Flush()
		}
	}
}
