package forgetypes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// AppendReviewAnswerMarker adds a hidden marker for interrupted delivery recovery.
func AppendReviewAnswerMarker(body, marker string) string {
	if marker == "" {
		return body
	}
	return body + "\n\n" + reviewAnswerMarker(marker)
}

// HasReviewAnswerMarker reports whether body carries the given marker.
func HasReviewAnswerMarker(body, marker string) bool {
	return marker != "" && strings.Contains(body, reviewAnswerMarker(marker))
}

func reviewAnswerMarker(marker string) string {
	return "<!-- faber-review-answer:" + marker + " -->"
}

// FindReviewAnswerInPages searches GitHub-compatible reviews or issue comments.
// Do not use the bounded feedback scan for recovery. A truncated search could
// mistake an existing answer for a missing one.
func FindReviewAnswerInPages(ctx context.Context, hc *http.Client, endpoint, pageSizeParam, marker string, setHeaders func(*http.Request)) (bool, error) {
	for page := 1; ; page++ {
		q := url.Values{pageSizeParam: {strconv.Itoa(ReviewPageSize)}, "page": {strconv.Itoa(page)}}
		items, err := readReviewAnswerPage(ctx, hc, endpoint+"?"+q.Encode(), setHeaders)
		if err != nil {
			return false, err
		}
		for _, item := range items {
			if !strings.EqualFold(item.State, "PENDING") && HasReviewAnswerMarker(item.Body, marker) {
				return true, nil
			}
		}
		if len(items) == 0 {
			return false, nil
		}
	}
}

type reviewAnswerItem struct {
	Body  string `json:"body"`
	State string `json:"state"`
}

func readReviewAnswerPage(ctx context.Context, hc *http.Client, endpoint string, setHeaders func(*http.Request)) (items []reviewAnswerItem, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	setHeaders(req)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list review answers returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("decode list review answers: %w", err)
	}
	return items, nil
}
