package hgapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

type HistoryRow struct {
	SeriesID        string `json:"series_id"`
	VidIndex        int    `json:"vid_index"`
	EpisodeCount    int    `json:"episode_cnt"`
	CurrentPlayTime int64  `json:"current_play_time"`
	LastWatchTime   int64  `json:"last_watch_time"`
}

type HistoryPage struct {
	Items      []HistoryRow
	NextOffset int64
	HasMore    bool
	// Native video progress pages move backwards through watch timestamps.
	TimestampCursor bool
}

// The endpoint returns data_list in an object, or data directly as an array.
// Validate the envelope before accepting an empty result so failures cannot
// accidentally be reconciled as an empty remote history.
func ParseHistoryPage(body []byte) (*HistoryPage, error) {
	var envelope struct {
		Code       *int            `json:"code"`
		Data       json.RawMessage `json:"data"`
		NextOffset int64           `json:"next_offset"`
		HasMore    *bool           `json:"has_more"`
		VideoData  *[]struct {
			SeriesID        string `json:"series_id"`
			VidIndex        int    `json:"vid_index"`
			EpisodeCount    int    `json:"episode_count"`
			CurrentPlayTime int64  `json:"current_play_time"`
			LastWatchTime   int64  `json:"last_watch_time"`
		} `json:"video_data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	data := bytes.TrimSpace(envelope.Data)
	if envelope.VideoData != nil {
		if envelope.Code == nil || *envelope.Code != 0 {
			return nil, fmt.Errorf("历史同步响应无效 (code=%v)", envelope.Code)
		}
		rows := *envelope.VideoData
		page := &HistoryPage{Items: make([]HistoryRow, 0, len(rows)), HasMore: len(rows) >= HistoryPageSize, TimestampCursor: true}
		if envelope.HasMore != nil {
			page.HasMore = *envelope.HasMore
		}
		for _, row := range rows {
			if row.SeriesID == "" || row.VidIndex < 1 || row.CurrentPlayTime < 0 || row.LastWatchTime <= 0 {
				return nil, fmt.Errorf("历史同步返回无效播放记录")
			}
			// These endpoints return a one-based watched episode number; the
			// business-facing HistoryRow keeps its existing zero-based index.
			page.Items = append(page.Items, HistoryRow{SeriesID: row.SeriesID, VidIndex: row.VidIndex - 1, EpisodeCount: row.EpisodeCount, CurrentPlayTime: row.CurrentPlayTime, LastWatchTime: row.LastWatchTime})
			if page.NextOffset == 0 || row.LastWatchTime < page.NextOffset {
				page.NextOffset = row.LastWatchTime
			}
		}
		return page, nil
	}
	if (envelope.Code != nil && *envelope.Code != 0) || len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return nil, fmt.Errorf("历史同步响应无效 (code=%v)", envelope.Code)
	}
	page := &HistoryPage{NextOffset: envelope.NextOffset}
	if envelope.HasMore != nil {
		page.HasMore = *envelope.HasMore
	}
	if data[0] == '[' {
		if err := json.Unmarshal(data, &page.Items); err != nil {
			return nil, err
		}
	} else {
		var object struct {
			Items      []HistoryRow `json:"data_list"`
			NextOffset int64        `json:"next_offset"`
			HasMore    *bool        `json:"has_more"`
		}
		if err := json.Unmarshal(data, &object); err != nil {
			return nil, err
		}
		page.Items, page.NextOffset = object.Items, object.NextOffset
		if object.HasMore != nil {
			page.HasMore = *object.HasMore
		}
	}
	if page.Items == nil {
		return nil, fmt.Errorf("历史同步响应缺少记录列表")
	}
	return page, nil
}

type FavoritesResponse struct {
	Code    *int `json:"code"`
	HasMore bool `json:"has_more"`
	Data    *struct {
		HasMore        bool                `json:"has_more"`
		NextOffset     int                 `json:"next_offset"`
		VideoShelfInfo *[]FavoriteShelfRow `json:"video_shelf_info"`
	} `json:"data"`
}

type FavoriteShelfRow struct {
	SeriesID       flexibleID `json:"series_id"`
	ModifyTime     int64      `json:"modify_time"`
	SeriesTitle    string     `json:"series_title"`
	SeriesCoverURL string     `json:"series_cover_url"`
	SeriesIntro    string     `json:"series_intro"`
	VideoData      struct {
		SeriesID    flexibleID `json:"series_id"`
		EpisodeCnt  int        `json:"episode_cnt"`
		Title       string     `json:"title"`
		Cover       string     `json:"cover"`
		Description string     `json:"video_desc"`
	} `json:"video_data"`
}

// flexibleID accepts the integer and string IDs emitted by different account
// API versions while preserving the exact decimal representation.
type flexibleID string

func (id *flexibleID) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*id = ""
		return nil
	}
	if data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		*id = flexibleID(strings.TrimSpace(value))
		return nil
	}
	if data[0] < '0' || data[0] > '9' {
		return fmt.Errorf("ID must be a string or decimal number")
	}
	for _, ch := range data {
		if ch < '0' || ch > '9' {
			return fmt.Errorf("ID must be a decimal number")
		}
	}
	*id = flexibleID(data)
	return nil
}

func parseFavoritesResponse(body []byte) (*FavoritesResponse, error) {
	var shelfResp FavoritesResponse

	if err := json.Unmarshal(body, &shelfResp); err != nil {
		return nil, fmt.Errorf("收藏书架响应解析失败: %w", err)
	}
	if shelfResp.Code == nil {
		return nil, fmt.Errorf("收藏书架响应缺少业务状态")
	}
	if *shelfResp.Code != 0 {
		return nil, fmt.Errorf("收藏书架接口业务失败 (code=%d)", *shelfResp.Code)
	}
	if shelfResp.Data == nil || shelfResp.Data.VideoShelfInfo == nil {
		return nil, fmt.Errorf("收藏书架返回不完整")
	}
	shelfResp.HasMore = shelfResp.HasMore || shelfResp.Data.HasMore
	return &shelfResp, nil
}

type LikesResponse struct {
	Code    *int `json:"code"`
	HasMore bool `json:"has_more"`
	Data    *struct {
		HasMore       bool      `json:"has_more"`
		NextOffset    int       `json:"next_offset"`
		MixedDataList []LikeRow `json:"mixed_data_list"`
	} `json:"data"`
}

type LikeRow struct {
	SeriesID       flexibleID    `json:"series_id"`
	BookID         flexibleID    `json:"book_id"`
	SeriesTitle    string        `json:"series_title"`
	SeriesCoverURL string        `json:"series_cover_url"`
	SeriesIntro    string        `json:"series_intro"`
	VideoData      LikeVideoData `json:"video_data"`
}

type LikeVideoData struct {
	SeriesID    flexibleID      `json:"series_id"`
	Vid         flexibleID      `json:"vid"`
	Title       string          `json:"title"`
	Cover       string          `json:"cover"`
	CoverURL    string          `json:"cover_url"`
	ThumbURL    string          `json:"thumb_url"`
	Description string          `json:"video_desc"`
	EpisodeCnt  int             `json:"episode_cnt"`
	DiggTime    int64           `json:"user_digg_timestamp_ms"`
	CreateTime  int64           `json:"create_time"`
	Detail      json.RawMessage `json:"video_detail"`
}

func (video LikeVideoData) DetailSeriesTitle() string {
	var detail struct {
		SeriesTitle string `json:"series_title"`
		Title       string `json:"title"`
	}
	if len(video.Detail) > 0 && json.Unmarshal(video.Detail, &detail) == nil {
		if detail.SeriesTitle != "" {
			return detail.SeriesTitle
		}
		return detail.Title
	}
	return ""
}

func parseLikesResponse(body []byte) (*LikesResponse, error) {
	var res LikesResponse

	if err := json.Unmarshal(body, &res); err != nil {
		return nil, err
	}
	if res.Code == nil {
		return nil, fmt.Errorf("点赞响应缺少业务状态")
	}
	if *res.Code != 0 {
		return nil, fmt.Errorf("点赞接口业务失败 (code=%d)", *res.Code)
	}
	if res.Data == nil {
		return nil, fmt.Errorf("点赞接口响应缺少 data")
	}
	res.HasMore = res.HasMore || res.Data.HasMore

	return &res, nil
}

type ReservationsResponse struct {
	Code *int `json:"code"`
	Data *struct {
		HasMore    bool `json:"has_more"`
		NextOffset int  `json:"next_offset"`
		Items      []struct {
			ItemID       string `json:"item_id"`
			Name         string `json:"name"`
			SubInfo      string `json:"sub_info"`
			Cover        string `json:"cover"`
			IsOnline     bool   `json:"is_online"`
			Expected     string `json:"expected_rec_text"`
			ScheduleTime int64  `json:"schedule_publish_time"`
			PlannedTime  int64  `json:"expected_publish_time"`
			Row          *struct {
				ID    string `json:"series_id"`
				IDStr string `json:"series_id_str"`
				Title string `json:"title"`
				Cover string `json:"cover"`
			} `json:"subscribe_data"`
		} `json:"subscribe_items"`
	} `json:"data"`
}

func parseReservationsResponse(body []byte) (*ReservationsResponse, error) {
	var res ReservationsResponse

	if err := json.Unmarshal(body, &res); err != nil {
		return nil, err
	}
	if res.Code == nil || *res.Code != 0 || res.Data == nil || res.Data.Items == nil {
		return nil, fmt.Errorf("预约接口返回不完整或业务失败")
	}

	return &res, nil
}
