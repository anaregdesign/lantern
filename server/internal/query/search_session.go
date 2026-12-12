package query

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anaregdesign/lantern/core/cache/lru"
)

const (
	searchCursorVersion = uint8(1)
	maxSearchCursorSize = 4096
)

var (
	errSearchCursorInvalid = errors.New("search cursor invalid")
	errSearchCursorStale   = errors.New("search cursor stale")
)

// Policy generations share one publication budget and page clone slot. The
// same lock protects retained sessions, retirement, and pending insertions.
type searchSessionWorkspace struct {
	mu              sync.Mutex
	pageCloneMu     sync.Mutex
	publishingBytes int64
}

// searchSessionStore owns endpoint-sticky, bounded result snapshots. A global
// index generation cursor is intentionally not used: the production churn
// scenario mutates the index hundreds of times per second, which would make a
// strict cursor stale between virtually every pair of pages (#1065).
type searchSessionStore[Hit comparable] struct {
	hits      HitOwnership[Hit]
	workspace *searchSessionWorkspace
	sessions  *lru.Cache[string, *searchSessionEntry[Hit]] // nil after retirement

	ttl      time.Duration
	maxHits  int
	maxBytes int64

	signingKey          [32]byte
	endpointFingerprint string
	now                 func() time.Time
}

// Entries and their owned hit payloads are immutable after insertion.
type searchSessionEntry[Hit comparable] struct {
	id          string
	requestHash [32]byte
	hits        []Hit
	firstOffset int
	limited     bool
	expiresAt   time.Time
}

type searchCursorPayload struct {
	Version             uint8  `json:"v"`
	SessionID           string `json:"s"`
	Offset              int    `json:"o"`
	RequestHash         string `json:"r"`
	ConfigFingerprint   string `json:"c"`
	EndpointFingerprint string `json:"e"`
	ExpiresUnixNano     int64  `json:"x"`
}

func newSearchSessionStore[Hit comparable](limits Limits, workspace *searchSessionWorkspace, hits HitOwnership[Hit]) *searchSessionStore[Hit] {
	store := &searchSessionStore[Hit]{
		hits:      hits,
		workspace: workspace,
		sessions:  lru.New[string, *searchSessionEntry[Hit]](limits.MaxSessions, uint64(max(limits.MaxSessionBytes, 0))),
		ttl:       limits.CursorTTL,
		maxHits:   limits.MaxSessionHits,
		maxBytes:  limits.MaxSessionBytes,
		now:       time.Now,
	}
	if _, err := rand.Read(store.signingKey[:]); err != nil {
		// Failure of the OS CSPRNG is unrecoverable for signed cursor issuance.
		// Keep the all-zero key only so the server remains constructible; create
		// refuses to issue sessions when it observes that sentinel.
		store.signingKey = [32]byte{}
	}
	sum := sha256.Sum256(store.signingKey[:])
	store.endpointFingerprint = hex.EncodeToString(sum[:16])
	return store
}

func (s *searchSessionStore[Hit]) maxRetainedHits() int {
	if s == nil {
		return 0
	}
	return s.maxHits
}

// create takes ownership of the hits after the first page on success.
// Admission charges the complete ranked window, including the first page.
func (s *searchSessionStore[Hit]) create(requestHash [32]byte, configFingerprint string, hits []Hit, limited bool, firstOffset int) (cursor []byte, admitted bool, err error) {
	if s == nil || firstOffset <= 0 || firstOffset >= len(hits) {
		return nil, false, nil
	}
	if s.signingKey == ([32]byte{}) {
		return nil, false, errors.New("search cursor signing key unavailable")
	}
	var size int64
	var empty Hit
	count := 0
	for _, hit := range hits {
		if hit == empty {
			continue
		}
		count++
		hitBytes := s.hits.Bytes(hit)
		if count > s.maxHits || hitBytes > s.maxBytes-size {
			return nil, false, nil
		}
		size += hitBytes
	}
	if count <= firstOffset || !s.reserveSessionPublication(size) {
		return nil, false, nil
	}
	defer s.releaseSessionPublication(size)
	owned := make([]Hit, 0, count-firstOffset)
	skipped := 0
	for _, hit := range hits {
		if hit == empty {
			continue
		}
		if skipped < firstOffset {
			skipped++
			continue
		}
		owned = append(owned, hit)
	}
	idBytes := make([]byte, 18)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, false, fmt.Errorf("mint search session id: %w", err)
	}
	now := s.now()
	entry := &searchSessionEntry[Hit]{
		id:          base64.RawURLEncoding.EncodeToString(idBytes),
		requestHash: requestHash,
		hits:        owned,
		firstOffset: firstOffset,
		limited:     limited,
		expiresAt:   now.Add(s.ttl),
	}

	s.workspace.mu.Lock()
	if s.sessions != nil {
		s.purgeExpiredLocked(now)
		admitted = s.sessions.Put(entry.id, entry, uint64(size))
	}
	s.workspace.mu.Unlock()
	if !admitted {
		return nil, false, nil
	}

	payload := s.payload(entry, firstOffset, configFingerprint)
	cursor, err = s.encode(payload)
	if err != nil {
		s.remove(entry.id)
		return nil, false, err
	}
	return cursor, true, nil
}

// page validates a continuation before touching the result snapshot, then
// returns owned hit clones so direct in-process callers cannot mutate the LRU.
func (s *searchSessionStore[Hit]) page(ctx context.Context, cursor []byte, requestHash [32]byte, configFingerprint string, limit int, reserve func(uint64) error) (hits []Hit, next []byte, truncated, limited bool, err error) {
	if s == nil || limit <= 0 {
		return nil, nil, false, false, errSearchCursorInvalid
	}
	payload, err := s.decode(cursor)
	if err != nil {
		return nil, nil, false, false, err
	}
	wantHash := base64.RawURLEncoding.EncodeToString(requestHash[:])
	if payload.RequestHash != wantHash || payload.ConfigFingerprint != configFingerprint || payload.EndpointFingerprint != s.endpointFingerprint {
		return nil, nil, false, false, fmt.Errorf("%w: request, configuration, or endpoint mismatch", errSearchCursorInvalid)
	}
	now := s.now()
	if payload.ExpiresUnixNano <= now.UnixNano() {
		s.remove(payload.SessionID)
		return nil, nil, false, false, fmt.Errorf("%w: cursor expired", errSearchCursorStale)
	}

	hits, more, limited, err := s.clonePage(ctx, payload, requestHash, limit, reserve)
	if err != nil {
		return nil, nil, false, false, err
	}
	if more {
		payload.Offset += len(hits)
		next, err = s.encode(payload)
		if err != nil {
			return nil, nil, false, false, err
		}
	}
	return hits, next, more || limited, limited, nil
}

// Refuse a saturated clone slot before retaining hit pointers. Waiting here
// would also hold the caller's Snapshot read gate. Create/remove never wait
// for a clone to finish.
func (s *searchSessionStore[Hit]) clonePage(ctx context.Context, payload searchCursorPayload, requestHash [32]byte, limit int, reserve func(uint64) error) (hits []Hit, more, limited bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	if !s.workspace.pageCloneMu.TryLock() {
		return nil, false, false, searchAdmissionSaturated()
	}
	defer s.workspace.pageCloneMu.Unlock()

	s.workspace.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.workspace.mu.Unlock()
		return nil, false, false, err
	}
	if s.sessions == nil {
		s.workspace.mu.Unlock()
		return nil, false, false, errSearchCursorStale
	}
	// Cursor validation before admission is insufficient if the session
	// expires while the request waits for the store mutex.
	s.purgeExpiredLocked(s.now())
	entry, ok := s.sessions.Peek(payload.SessionID)
	if !ok {
		s.workspace.mu.Unlock()
		return nil, false, false, fmt.Errorf("%w: session evicted or expired", errSearchCursorStale)
	}
	// The signed offset is absolute in the original ranked window.
	if entry.requestHash != requestHash || entry.expiresAt.UnixNano() != payload.ExpiresUnixNano ||
		payload.Offset < entry.firstOffset || payload.Offset >= entry.firstOffset+len(entry.hits) {
		s.workspace.mu.Unlock()
		return nil, false, false, fmt.Errorf("%w: session position mismatch", errSearchCursorInvalid)
	}
	start := payload.Offset - entry.firstOffset
	end := min(start+limit, len(entry.hits))
	page := entry.hits[start:end]
	if reserve != nil {
		// Reserve the exact page's detached copies before retaining any
		// pointers or changing the session's eviction position. Payloads
		// are immutable and sizing does not read Graph or clone values.
		const shellBytes = uint64(2 << 10)
		bytes := shellBytes
		for _, hit := range page {
			bytes += 2*uint64(s.hits.Bytes(hit)) + shellBytes
		}
		if err := reserve(bytes); err != nil {
			s.workspace.mu.Unlock()
			return nil, false, false, err
		}
	}
	if err := ctx.Err(); err != nil {
		s.workspace.mu.Unlock()
		return nil, false, false, err
	}
	// Pin just this page. Eviction can release all its other hits during cloning.
	hits = slices.Clone(page)
	limited = entry.limited
	more = end < len(entry.hits)
	// Promote only cursors accepted against the exact stored session binding.
	s.sessions.Get(entry.id)
	s.workspace.mu.Unlock()

	for i, hit := range hits {
		if err := ctx.Err(); err != nil {
			return nil, false, false, err
		}
		hits[i] = s.hits.Clone(hit)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	return hits, more, limited, nil
}

func (s *searchSessionStore[Hit]) payload(entry *searchSessionEntry[Hit], offset int, configFingerprint string) searchCursorPayload {
	return searchCursorPayload{
		Version:             searchCursorVersion,
		SessionID:           entry.id,
		Offset:              offset,
		RequestHash:         base64.RawURLEncoding.EncodeToString(entry.requestHash[:]),
		ConfigFingerprint:   configFingerprint,
		EndpointFingerprint: s.endpointFingerprint,
		ExpiresUnixNano:     entry.expiresAt.UnixNano(),
	}
}

func (s *searchSessionStore[Hit]) encode(payload searchCursorPayload) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal search cursor: %w", err)
	}
	mac := hmac.New(sha256.New, s.signingKey[:])
	_, _ = mac.Write(raw)
	signature := mac.Sum(nil)
	encodedPayload := base64.RawURLEncoding.EncodeToString(raw)
	encodedSignature := base64.RawURLEncoding.EncodeToString(signature)
	return []byte(encodedPayload + "." + encodedSignature), nil
}

func (s *searchSessionStore[Hit]) decode(cursor []byte) (searchCursorPayload, error) {
	if len(cursor) == 0 || len(cursor) > maxSearchCursorSize {
		return searchCursorPayload{}, fmt.Errorf("%w: empty or oversized", errSearchCursorInvalid)
	}
	parts := strings.Split(string(cursor), ".")
	if len(parts) != 2 {
		return searchCursorPayload{}, fmt.Errorf("%w: malformed envelope", errSearchCursorInvalid)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return searchCursorPayload{}, fmt.Errorf("%w: payload encoding", errSearchCursorInvalid)
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return searchCursorPayload{}, fmt.Errorf("%w: signature encoding", errSearchCursorInvalid)
	}
	mac := hmac.New(sha256.New, s.signingKey[:])
	_, _ = mac.Write(raw)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return searchCursorPayload{}, fmt.Errorf("%w: signature mismatch", errSearchCursorInvalid)
	}
	var payload searchCursorPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return searchCursorPayload{}, fmt.Errorf("%w: payload JSON", errSearchCursorInvalid)
	}
	if payload.Version != searchCursorVersion || payload.SessionID == "" || payload.RequestHash == "" || payload.EndpointFingerprint == "" {
		return searchCursorPayload{}, fmt.Errorf("%w: unsupported or incomplete payload", errSearchCursorInvalid)
	}
	return payload, nil
}

func (s *searchSessionStore[Hit]) purgeExpiredLocked(now time.Time) {
	s.sessions.DeleteIf(func(_ string, entry *searchSessionEntry[Hit]) bool {
		return !entry.expiresAt.After(now)
	})
}

func (s *searchSessionStore[Hit]) retire() {
	s.workspace.mu.Lock()
	s.sessions = nil
	s.workspace.mu.Unlock()
}

func (s *searchSessionStore[Hit]) remove(id string) {
	s.workspace.mu.Lock()
	if s.sessions != nil {
		s.sessions.Delete(id)
	}
	s.workspace.mu.Unlock()
}

func (s *searchSessionStore[Hit]) reserveSessionPublication(size int64) bool {
	s.workspace.mu.Lock()
	defer s.workspace.mu.Unlock()
	if s.sessions == nil || size > s.maxBytes-s.workspace.publishingBytes {
		return false
	}
	s.workspace.publishingBytes += size
	return true
}

func (s *searchSessionStore[Hit]) releaseSessionPublication(size int64) {
	s.workspace.mu.Lock()
	s.workspace.publishingBytes -= size
	s.workspace.mu.Unlock()
}
