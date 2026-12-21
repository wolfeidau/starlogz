package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/wolfeidau/starlogz/internal/store"
)

var errInvalidCursor = errors.New("invalid_cursor")

const (
	cursorVersion            = 1
	maxCursorLength          = 1024
	insightHistoryCursorKind = "insight_history"
	insightListCursorKind    = "insight_list"
	insightSearchCursorKind  = "insight_search"
)

type cursorPayload struct {
	Version     int     `json:"v"`
	Kind        string  `json:"o"`
	FilterHash  string  `json:"f"`
	RankBits    *uint32 `json:"r,omitempty"`
	UpdatedAtUS *int64  `json:"u,omitempty"`
	ID          string  `json:"i,omitempty"`
	Revision    *int    `json:"n,omitempty"`
}

type decodedCursor struct {
	Payload   cursorPayload
	UpdatedAt time.Time
	ID        uuid.UUID
}

func encodeInsightListCursor(projectID uuid.UUID, tag string, statuses, categories []string, keyed store.InsightKeyedFilter, cursor *store.InsightListCursor) (string, error) {
	updatedAtUS := cursor.UpdatedAt.UnixMicro()
	payload := cursorPayload{
		Version:     cursorVersion,
		Kind:        insightListCursorKind,
		FilterHash:  insightListFilterHash(projectID, tag, statuses, categories, keyed),
		UpdatedAtUS: &updatedAtUS,
		ID:          cursor.ID.String(),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

func decodeInsightListCursor(value string, projectID uuid.UUID, tag string, statuses, categories []string, keyed store.InsightKeyedFilter) (*store.InsightListCursor, error) {
	decoded, err := decodeCursor(value, insightListCursorKind, insightListFilterHash(projectID, tag, statuses, categories, keyed))
	if err != nil || decoded == nil {
		return nil, err
	}
	return &store.InsightListCursor{UpdatedAt: decoded.UpdatedAt, ID: decoded.ID}, nil
}

func canonicalNonDefaultStatuses(statuses []string) []string {
	if len(statuses) == 0 {
		return nil
	}
	canonical := canonicalStringSet(statuses)
	if len(canonical) == 1 && canonical[0] == store.InsightStatusActive {
		return nil
	}
	return canonical
}

func canonicalKeyedFilter(keyed store.InsightKeyedFilter) store.InsightKeyedFilter {
	if keyed == "" || keyed == store.InsightKeyedAll {
		return ""
	}
	return keyed
}

func insightListFilterHash(projectID uuid.UUID, tag string, statuses, categories []string, keyed store.InsightKeyedFilter) string {
	normStatuses := canonicalNonDefaultStatuses(statuses)
	normCategories := canonicalStringSet(categories)
	normKeyed := canonicalKeyedFilter(keyed)
	if len(normStatuses) == 0 && len(normCategories) == 0 && normKeyed == "" {
		filter := make([]byte, 0, len(insightListCursorKind)+1+len(projectID)+len(tag))
		filter = append(filter, insightListCursorKind...)
		filter = append(filter, 0)
		filter = append(filter, projectID[:]...)
		filter = append(filter, tag...)
		sum := sha256.Sum256(filter)
		return base64.RawURLEncoding.EncodeToString(sum[:])
	}
	filter, _ := json.Marshal(struct {
		Kind       string                   `json:"operation"`
		ProjectID  uuid.UUID                `json:"project_id"`
		Tag        string                   `json:"tag"`
		Statuses   []string                 `json:"statuses,omitempty"`
		Categories []string                 `json:"categories,omitempty"`
		Keyed      store.InsightKeyedFilter `json:"keyed,omitempty"`
	}{
		Kind: insightListCursorKind, ProjectID: projectID, Tag: tag,
		Statuses: normStatuses, Categories: normCategories, Keyed: normKeyed,
	})
	sum := sha256.Sum256(filter)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func encodeInsightHistoryCursor(projectID, insightID uuid.UUID, cursor *store.InsightHistoryCursor) (string, error) {
	payload := cursorPayload{
		Version:    cursorVersion,
		Kind:       insightHistoryCursorKind,
		FilterHash: insightHistoryFilterHash(projectID, insightID),
		Revision:   &cursor.Revision,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

func decodeInsightHistoryCursor(value string, projectID, insightID uuid.UUID) (*store.InsightHistoryCursor, error) {
	payload, err := decodeCursorPayload(value)
	if err != nil || payload == nil {
		return nil, err
	}
	if payload.Version != cursorVersion || payload.Kind != insightHistoryCursorKind ||
		payload.FilterHash != insightHistoryFilterHash(projectID, insightID) || payload.Revision == nil ||
		*payload.Revision <= 0 || *payload.Revision > store.MaxInsightRevision || payload.RankBits != nil ||
		payload.UpdatedAtUS != nil || payload.ID != "" {
		return nil, errInvalidCursor
	}
	return &store.InsightHistoryCursor{Revision: *payload.Revision}, nil
}

func insightHistoryFilterHash(projectID, insightID uuid.UUID) string {
	filter := make([]byte, 0, len(insightHistoryCursorKind)+len(projectID)+len(insightID))
	filter = append(filter, insightHistoryCursorKind...)
	filter = append(filter, projectID[:]...)
	filter = append(filter, insightID[:]...)
	sum := sha256.Sum256(filter)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func encodeInsightSearchCursor(projectID uuid.UUID, query string, queryMode store.SearchQueryMode, tags []string, tagMode store.SearchTagMode, excludeIDs []uuid.UUID, statuses, categories []string, keyed store.InsightKeyedFilter, cursor *store.InsightSearchCursor) (string, error) {
	updatedAtUS := cursor.UpdatedAt.UnixMicro()
	rankBits := math.Float32bits(cursor.Rank)
	payload := cursorPayload{
		Version:     cursorVersion,
		Kind:        insightSearchCursorKind,
		FilterHash:  insightSearchFilterHash(projectID, query, queryMode, tags, tagMode, excludeIDs, statuses, categories, keyed),
		RankBits:    &rankBits,
		UpdatedAtUS: &updatedAtUS,
		ID:          cursor.ID.String(),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

func decodeInsightSearchCursor(value string, projectID uuid.UUID, query string, queryMode store.SearchQueryMode, tags []string, tagMode store.SearchTagMode, excludeIDs []uuid.UUID, statuses, categories []string, keyed store.InsightKeyedFilter) (*store.InsightSearchCursor, error) {
	decoded, err := decodeCursor(value, insightSearchCursorKind, insightSearchFilterHash(projectID, query, queryMode, tags, tagMode, excludeIDs, statuses, categories, keyed))
	if err != nil || decoded == nil {
		return nil, err
	}
	if decoded.Payload.RankBits == nil {
		return nil, errInvalidCursor
	}
	rank := math.Float32frombits(*decoded.Payload.RankBits)
	if math.IsNaN(float64(rank)) || math.IsInf(float64(rank), 0) || rank < 0 {
		return nil, errInvalidCursor
	}
	return &store.InsightSearchCursor{Rank: rank, UpdatedAt: decoded.UpdatedAt, ID: decoded.ID}, nil
}

func decodeCursor(value, kind, filterHash string) (*decodedCursor, error) {
	payload, err := decodeCursorPayload(value)
	if err != nil || payload == nil {
		return nil, err
	}
	if payload.Version != cursorVersion || payload.Kind != kind || payload.FilterHash != filterHash ||
		payload.UpdatedAtUS == nil || payload.Revision != nil {
		return nil, errInvalidCursor
	}
	id, err := uuid.Parse(payload.ID)
	if err != nil || id == uuid.Nil {
		return nil, errInvalidCursor
	}
	return &decodedCursor{Payload: *payload, UpdatedAt: time.UnixMicro(*payload.UpdatedAtUS).UTC(), ID: id}, nil
}

func decodeCursorPayload(value string) (*cursorPayload, error) {
	if value == "" {
		return nil, nil
	}
	if len(value) > maxCursorLength {
		return nil, errInvalidCursor
	}

	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return nil, errInvalidCursor
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	payload := &cursorPayload{}
	if err := decoder.Decode(payload); err != nil {
		return nil, errInvalidCursor
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errInvalidCursor
	}
	return payload, nil
}

func canonicalStringSet(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	normalised := make([]string, len(values))
	copy(normalised, values)
	slices.Sort(normalised)
	return slices.Compact(normalised)
}

func canonicalSearchTags(tags []string) []string {
	normalised := make([]string, len(tags))
	copy(normalised, tags)
	slices.Sort(normalised)
	return slices.Compact(normalised)
}

func canonicalSearchExcludeIDs(ids []uuid.UUID) []uuid.UUID {
	canonical := slices.Clone(ids)
	slices.SortFunc(canonical, func(a, b uuid.UUID) int {
		return bytes.Compare(a[:], b[:])
	})
	return slices.Compact(canonical)
}

func insightSearchFilterHash(projectID uuid.UUID, query string, queryMode store.SearchQueryMode, tags []string, tagMode store.SearchTagMode, excludeIDs []uuid.UUID, statuses, categories []string, keyed store.InsightKeyedFilter) string {
	filter, _ := json.Marshal(struct {
		Kind       string                   `json:"operation"`
		ProjectID  uuid.UUID                `json:"project_id"`
		Query      string                   `json:"query"`
		QueryMode  store.SearchQueryMode    `json:"query_mode"`
		Tags       []string                 `json:"tags"`
		TagMode    store.SearchTagMode      `json:"tag_mode"`
		ExcludeIDs []uuid.UUID              `json:"exclude_ids,omitempty"`
		Statuses   []string                 `json:"statuses,omitempty"`
		Categories []string                 `json:"categories,omitempty"`
		Keyed      store.InsightKeyedFilter `json:"keyed,omitempty"`
	}{
		Kind: insightSearchCursorKind, ProjectID: projectID,
		Query: query, QueryMode: queryMode,
		Tags: canonicalSearchTags(tags), TagMode: tagMode,
		ExcludeIDs: canonicalSearchExcludeIDs(excludeIDs),
		Statuses:   canonicalNonDefaultStatuses(statuses),
		Categories: canonicalStringSet(categories),
		Keyed:      canonicalKeyedFilter(keyed),
	})
	sum := sha256.Sum256(filter)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
