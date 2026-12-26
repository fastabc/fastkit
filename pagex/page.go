package pagex

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// ErrInvalidPageQuery identifies malformed, conflicting, or out-of-range paging inputs.
	ErrInvalidPageQuery = errors.New("pagex: invalid pagination parameters")
	// ErrInvalidPolicy identifies a misconfigured pagination Policy.
	ErrInvalidPolicy = errors.New("pagex: invalid page policy")
)

// Page is a generic pagination response envelope whose Items slice is never nil
// when created with NewPage.
type Page[T any] struct {
	Items      []T    `json:"items"`
	Total      int    `json:"total,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Offset     int    `json:"offset,omitempty"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// NewPage wraps items into a Page ensuring non-nil Items for JSON encoding as [].
func NewPage[T any](items []T) Page[T] {
	if items == nil {
		items = make([]T, 0)
	}
	return Page[T]{Items: items}
}

// Mode selects supported pagination styles for an endpoint.
type Mode uint8

const (
	ModeOffset Mode = 1 << iota
	ModeNumber
	ModeCursor
)

// Policy declares accepted pagination query grammar. Zero value allows offset
// paging with default limit 50 and max limit 200.
type Policy struct {
	Modes          Mode
	DefaultLimit   int
	MaxLimit       int
	MaxOffset      int
	LimitParam     string
	CursorParam    string
	MaxCursorBytes int // defaults to 2048
}

// Query holds validated pagination parameters.
type Query struct {
	Limit  int
	Offset int
	Page   int
	Cursor string
}

// ParseQuery extracts and validates pagination query parameters from r.
func ParseQuery(r *http.Request, policy Policy) (Query, error) {
	if r == nil || r.URL == nil {
		return Query{}, ErrInvalidPageQuery
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return Query{}, ErrInvalidPageQuery
	}
	return ParseValues(q, policy)
}

// ParseValues validates an already-decoded url.Values map against policy.
func ParseValues(q url.Values, policy Policy) (Query, error) {
	maxLimit := policy.MaxLimit
	if maxLimit == 0 {
		maxLimit = 200
	}
	defaultLimit := policy.DefaultLimit
	if defaultLimit == 0 {
		defaultLimit = min(50, maxLimit)
	}
	modes := policy.Modes
	if modes == 0 {
		modes = ModeOffset
	}
	limitParam, cursorParam := policy.LimitParam, policy.CursorParam
	if limitParam == "" {
		limitParam = "limit"
	}
	if cursorParam == "" {
		cursorParam = "cursor"
	}
	if defaultLimit < 1 || defaultLimit > maxLimit || policy.MaxOffset < 0 || policy.MaxCursorBytes < 0 ||
		modes & ^(ModeOffset|ModeNumber|ModeCursor) != 0 ||
		limitParam == cursorParam || limitParam == "cursor" || cursorParam == "limit" ||
		limitParam == "offset" || limitParam == "page" || cursorParam == "offset" || cursorParam == "page" {
		return Query{}, ErrInvalidPolicy
	}
	if limitParam != "limit" && q.Has("limit") || cursorParam != "cursor" && q.Has("cursor") {
		return Query{}, ErrInvalidPageQuery
	}
	var err error
	page := Query{Limit: defaultLimit}
	if values, ok := q[limitParam]; ok {
		page.Limit, err = readDecimal(values)
		if err != nil || page.Limit < 1 || page.Limit > maxLimit {
			return Query{}, fmt.Errorf("%w: %s", ErrInvalidPageQuery, limitParam)
		}
	}
	offset, hasOffset := q["offset"]
	number, hasPage := q["page"]
	cursor, hasCursor := q[cursorParam]
	if hasOffset && (hasPage || hasCursor) || hasPage && hasCursor {
		return Query{}, ErrInvalidPageQuery
	}
	if hasOffset {
		page.Offset, err = readDecimal(offset)
		if err != nil || modes&ModeOffset == 0 {
			return Query{}, fmt.Errorf("%w: offset", ErrInvalidPageQuery)
		}
	}
	if hasPage {
		page.Page, err = readDecimal(number)
		if err != nil || page.Page < 1 || modes&ModeNumber == 0 || page.Page-1 > math.MaxInt/page.Limit {
			return Query{}, fmt.Errorf("%w: page", ErrInvalidPageQuery)
		}
		page.Offset = (page.Page - 1) * page.Limit
	}
	// Callers commonly form the exclusive end offset. Reject overflow even
	// when the offset or page-to-offset multiplication itself fits in int.
	if page.Offset > math.MaxInt-page.Limit || policy.MaxOffset > 0 && page.Offset > policy.MaxOffset {
		return Query{}, ErrInvalidPageQuery
	}
	if hasCursor {
		maxBytes := policy.MaxCursorBytes
		if maxBytes == 0 {
			maxBytes = 2048
		}
		if modes&ModeCursor == 0 || len(cursor) != 1 || len(cursor[0]) == 0 || len(cursor[0]) > maxBytes ||
			!utf8.ValidString(cursor[0]) || strings.IndexFunc(cursor[0], unicode.IsControl) >= 0 {
			return Query{}, fmt.Errorf("%w: %s", ErrInvalidPageQuery, cursorParam)
		}
		page.Cursor = cursor[0]
	}
	return page, nil
}

func readDecimal(values []string) (int, error) {
	if len(values) != 1 || values[0] == "" {
		return 0, ErrInvalidPageQuery
	}
	for _, c := range []byte(values[0]) {
		if c < '0' || c > '9' {
			return 0, ErrInvalidPageQuery
		}
	}
	return strconv.Atoi(values[0])
}
