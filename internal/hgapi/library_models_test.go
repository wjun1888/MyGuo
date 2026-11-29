package hgapi

import (
	"strings"
	"testing"
)

func TestParseFavoritesResponseKeepsPartialPage(t *testing.T) {
	for _, body := range []string{
		`{"code":0,"has_more":true,"data":{"next_offset":20,"video_shelf_info":[{"series_id":"710000000000001"}]}}`,
		`{"code":0,"data":{"has_more":true,"next_offset":20,"video_shelf_info":[{"video_data":{"series_id":710000000000001,"episode_cnt":8},"series_title":"nested row","series_cover_url":"https://media.invalid/cover.jpg"}]}}`,
	} {
		response, err := parseFavoritesResponse([]byte(body))
		if err != nil {
			t.Fatalf("parseFavoritesResponse(%s) error = %v", body, err)
		}
		if !response.HasMore || response.Data == nil || response.Data.VideoShelfInfo == nil || len(*response.Data.VideoShelfInfo) != 1 || response.Data.NextOffset != 20 {
			t.Fatalf("partial favorites response = %#v", response)
		}
	}
	nested, err := parseFavoritesResponse([]byte(`{"code":0,"data":{"video_shelf_info":[{"video_data":{"series_id":710000000000001,"episode_cnt":8}}]}}`))
	if err != nil || string((*nested.Data.VideoShelfInfo)[0].VideoData.SeriesID) != "710000000000001" {
		t.Fatalf("nested numeric favorite ID = %#v, %v", nested, err)
	}
}

func TestParseFavoritesResponseRejectsMissingShelf(t *testing.T) {
	_, err := parseFavoritesResponse([]byte(`{"code":0,"data":{"has_more":false}}`))
	if err == nil || !strings.Contains(err.Error(), "不完整") {
		t.Fatalf("parseFavoritesResponse() error = %v, want incomplete shelf error", err)
	}
}

func TestParseLikesResponseTreatsMissingOrNilListAsEmpty(t *testing.T) {
	for _, body := range []string{
		`{"code":0,"data":{}}`,
		`{"code":0,"data":{"mixed_data_list":null}}`,
		`{"code":0,"data":{"mixed_data_list":[]}}`,
	} {
		response, err := parseLikesResponse([]byte(body))
		if err != nil {
			t.Fatalf("parseLikesResponse(%s) error = %v", body, err)
		}
		if response.Data == nil || len(response.Data.MixedDataList) != 0 {
			t.Fatalf("empty likes response = %#v", response)
		}
	}
}

func TestParseLikesResponseAcceptsNumericIDsAndNestedMetadata(t *testing.T) {
	body := `{"code":0,"data":{"has_more":true,"next_offset":1,"mixed_data_list":[{"video_data":{"series_id":710000000000001,"vid":710000000000101,"episode_cnt":12,"video_detail":{"series_title":"详情标题"}}}]}}`
	response, err := parseLikesResponse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	row := response.Data.MixedDataList[0]
	if !response.HasMore || response.Data.NextOffset != 1 || string(row.VideoData.SeriesID) != "710000000000001" || string(row.VideoData.Vid) != "710000000000101" || row.VideoData.DetailSeriesTitle() != "详情标题" {
		t.Fatalf("numeric/nested likes row = %#v, has_more=%v", row, response.HasMore)
	}
}

func TestParseLikesResponseStillRejectsMissingDataOrFailureCode(t *testing.T) {
	for _, body := range []string{
		`{"code":0}`,
		`{"code":100103,"data":{}}`,
		`{"data":{}}`,
	} {
		if _, err := parseLikesResponse([]byte(body)); err == nil {
			t.Fatalf("parseLikesResponse(%s) unexpectedly succeeded", body)
		}
	}
}
