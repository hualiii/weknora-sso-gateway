package reviewstore

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"weknora-sso-gateway/internal/auth"
)

// ReviewStatus is the lifecycle of a held upload:
//
//	pending ──approve──▶ approved          (spool deleted after successful replay)
//	   │ ──reject───▶ rejected           (spool deleted immediately)
//	   └─replay 401─▶ expired            (uploader's WeKnora token died before
//	                                       the decision; spool deleted, uploader
//	                                       asked to upload again)
//
// A replay that fails for other reasons (upstream 5xx, network) flips the item
// back to pending with LastError set, so the reviewer can simply retry.
type ReviewStatus string

const (
	ReviewPending  ReviewStatus = "pending"
	ReviewApproved ReviewStatus = "approved"
	ReviewRejected ReviewStatus = "rejected"
	ReviewExpired  ReviewStatus = "expired"
)

// ReviewItem is one held ingestion request.
type ReviewItem struct {
	ID string `json:"id"`

	// KB context, for display and for permission checks.
	KBID   string `json:"kb_id"`
	KBName string `json:"kb_name"`
	KBType string `json:"kb_type"`

	// Everything needed to replay the request byte-for-byte against the
	// upstream. The captured Bearer is the uploader's own WeKnora JWT, so the
	// replayed upload lands under the same identity and tenant as the
	// original attempt would have.
	Method      string `json:"method"`
	Path        string `json:"path"`
	Query       string `json:"query,omitempty"`
	ContentType string `json:"content_type"`
	AuthHeader  string `json:"auth_header"`
	TenantID    string `json:"tenant_id,omitempty"`
	BodyFile    string `json:"body_file"`
	BodySize    int64  `json:"body_size"`

	// Display fields for the review page.
	Title string `json:"title"`

	// ContentHash identifies the payload (file bytes for uploads, raw body
	// for JSON ingestion). It powers the duplicate-submission guard: one
	// pending copy per KB, re-submits mirror the original instead of
	// queueing again.
	ContentHash string `json:"content_hash,omitempty"`

	// BatchID groups a folder upload into one approval. The first held file
	// of a burst becomes the root (BatchID == ID); later files within the
	// batch window join the same batch. One decision on any member applies
	// to the whole batch; empty means a standalone submission.
	BatchID string `json:"batch_id,omitempty"`

	// BatchCount mirrors the current batch size for the review UI. They are
	// refreshed whenever the item list is served, so the persisted values
	// are only a cache.
	BatchCount  int      `json:"batch_count,omitempty"`
	BatchTitles []string `json:"batch_titles,omitempty"`

	UploaderID    string `json:"uploader_id"`
	UploaderEmail string `json:"uploader_email"`
	UploaderName  string `json:"uploader_name"`

	// Reviewers are the space (tenant) owners resolved from the tenant
	// member list; a space may have several. Empty means "nobody matched"
	// and only REVIEW_ADMINS may decide.
	ReviewerEmails []string `json:"reviewer_emails,omitempty"`
	ReviewerNames  []string `json:"reviewer_names,omitempty"`

	// Deprecated: single-reviewer fields from before the space-owner model.
	// Kept only so persisted items written by older builds still load; the
	// values are folded into the slices at startup.
	ReviewerEmail string `json:"reviewer_email,omitempty"`
	ReviewerName  string `json:"reviewer_name,omitempty"`

	Status    ReviewStatus `json:"status"`
	LastError string       `json:"last_error,omitempty"`

	// DecidedBy records who made the terminal call: "web:<email>" from the
	// dialog, or "dingtalk:<email>" via the one-tap approval page.
	DecidedBy string `json:"decided_by,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	DecidedAt time.Time `json:"decided_at,omitempty"`

	// processing is an in-memory latch against double approve/reject while a
	// replay is in flight. Never persisted: a crash mid-replay leaves the
	// item pending on disk and the reviewer can retry.
	processing bool `json:"-"`
}

// ReviewStore persists held uploads under <dataDir>/review. One JSON file per
// item (crash-safe atomic writes) plus one spool file with the raw request
// body. The in-memory map is rebuilt at startup so pending items survive
// gateway restarts.
type ReviewStore struct {
	mu        sync.Mutex
	dir       string
	itemsDir  string
	filesDir  string
	items     map[string]*ReviewItem
	maxBody   int64
	retention time.Duration
}

func NewReviewStore(dataDir string, maxBodyMB, retentionDays int) (*ReviewStore, error) {
	dir := filepath.Join(dataDir, "review")
	s := &ReviewStore{
		dir:       dir,
		itemsDir:  filepath.Join(dir, "items"),
		filesDir:  filepath.Join(dir, "files"),
		items:     map[string]*ReviewItem{},
		maxBody:   int64(maxBodyMB) << 20,
		retention: time.Duration(retentionDays) * 24 * time.Hour,
	}
	for _, d := range []string{dir, s.itemsDir, s.filesDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	go s.janitor()
	return s, nil
}

func (s *ReviewStore) load() error {
	entries, err := os.ReadDir(s.itemsDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.itemsDir, e.Name()))
		if err != nil {
			continue
		}
		var item ReviewItem
		if err := json.Unmarshal(raw, &item); err != nil {
			log.Printf("review store: skipping corrupt item %s: %v", e.Name(), err)
			continue
		}
		item.normalizeReviewers()
		s.items[item.ID] = &item
	}
	return nil
}

// normalizeReviewers folds the deprecated single-reviewer fields into the
// slice form so permission checks only ever look at ReviewerEmails.
func (i *ReviewItem) normalizeReviewers() {
	if len(i.ReviewerEmails) == 0 && i.ReviewerEmail != "" {
		i.ReviewerEmails = []string{i.ReviewerEmail}
		i.ReviewerNames = []string{i.ReviewerName}
	}
}

// HasReviewer reports whether any space owner was resolved for the item.
func (i *ReviewItem) HasReviewer() bool {
	return len(i.ReviewerEmails) > 0 || i.ReviewerEmail != ""
}

// IsReviewer reports whether the (lower-cased) email belongs to one of the
// resolved space owners.
func (i *ReviewItem) IsReviewer(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	for _, e := range i.ReviewerEmails {
		if strings.ToLower(e) == email {
			return true
		}
	}
	return i.ReviewerEmail != "" && strings.ToLower(i.ReviewerEmail) == email
}

// Create assigns an ID and persists the item. The caller has already spooled
// the body to BodyFile.
func (s *ReviewStore) Create(item *ReviewItem) error {
	id, err := auth.RandomToken()
	if err != nil {
		return err
	}
	item.ID = id
	item.CreatedAt = time.Now()
	item.Status = ReviewPending

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.persistLocked(item); err != nil {
		return err
	}
	s.items[item.ID] = item
	return nil
}

func (s *ReviewStore) persistLocked(item *ReviewItem) error {
	raw, err := json.MarshalIndent(item, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.itemsDir, item.ID+".json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.itemsDir, item.ID+".json"))
}

// List returns items newest first. An empty status filter returns everything.
func (s *ReviewStore) List(status ReviewStatus) []*ReviewItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*ReviewItem, 0, len(s.items))
	for _, item := range s.items {
		if status == "" || item.Status == status {
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (s *ReviewStore) Get(id string) *ReviewItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.items[id]
}

// FindPendingDuplicate returns the pending item with the same content in the
// same KB, if any. Decided items never block: approved content is deduplicated
// by WeKnora itself, rejected content may legitimately be re-submitted.
func (s *ReviewStore) FindPendingDuplicate(kbID, contentHash string) *ReviewItem {
	if kbID == "" || contentHash == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.items {
		if item.Status == ReviewPending && item.KBID == kbID && item.ContentHash == contentHash {
			return item
		}
	}
	return nil
}

// Claim hands out a pending item for processing and latches it so a second
// concurrent decision is rejected. The caller must Finish or Release.
func (s *ReviewStore) Claim(id string) *ReviewItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[id]
	if item == nil || item.Status != ReviewPending || item.processing {
		return nil
	}
	item.processing = true
	return item
}

// Finish records a terminal decision and drops the spool.
func (s *ReviewStore) Finish(id string, status ReviewStatus, lastErr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[id]
	if item == nil {
		return
	}
	item.Status = status
	item.LastError = lastErr
	item.DecidedAt = time.Now()
	item.processing = false
	_ = s.persistLocked(item)
	s.removeBodyLocked(item)
}

// UpdateReviewers rewrites the resolved space owners of an item and
// persists it. Used by the startup refresh for pending items recorded by
// older builds under the KB-creator model.
func (s *ReviewStore) UpdateReviewers(id string, emails, names []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[id]
	if item == nil {
		return
	}
	item.ReviewerEmails = emails
	item.ReviewerNames = names
	item.ReviewerEmail = ""
	item.ReviewerName = ""
	_ = s.persistLocked(item)
}

// SetAuthHeader updates the stored credentials of a held request (used when
// the replay refreshed the uploader's token) and persists it.
func (s *ReviewStore) SetAuthHeader(id, auth string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[id]
	if item == nil {
		return
	}
	item.AuthHeader = auth
	_ = s.persistLocked(item)
}

// SetTenantID updates the replay tenant header of a held item. An empty value
// clears it: the replay then carries no X-Tenant-ID and WeKnora resolves the
// workspace from the JWT claim, which is what the original browser request
// (which never sends the header) relies on.
func (s *ReviewStore) SetTenantID(id, tenantID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[id]
	if item == nil {
		return
	}
	item.TenantID = tenantID
	_ = s.persistLocked(item)
}

// SetBatchID assigns a held item to an upload batch (folder upload). Empty
// batchID marks a standalone submission.
func (s *ReviewStore) SetBatchID(id, batchID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[id]
	if item == nil {
		return
	}
	item.BatchID = batchID
	_ = s.persistLocked(item)
}

// FindJoinableBatch returns the oldest pending item the given upload can
// join: same uploader, same KB, same endpoint, held within the batch window
// — the shape of a folder upload firing its files in a quick burst. nil when
// no such item exists (standalone upload).
func (s *ReviewStore) FindJoinableBatch(uploaderID, kbID, method, path string, window time.Duration) *ReviewItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *ReviewItem
	for _, it := range s.items {
		if it.Status != ReviewPending || it.processing {
			continue
		}
		if it.UploaderID != uploaderID || it.KBID != kbID || it.Method != method || it.Path != path {
			continue
		}
		if time.Since(it.CreatedAt) > window {
			continue
		}
		if best == nil || it.CreatedAt.Before(best.CreatedAt) {
			best = it
		}
	}
	return best
}

// BatchMembers returns every item carrying the given batch id, oldest first.
// Includes the root itself.
func (s *ReviewStore) BatchMembers(batchID string) []*ReviewItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	members := make([]*ReviewItem, 0, 4)
	for _, it := range s.items {
		if it.BatchID == batchID {
			members = append(members, it)
		}
	}
	sort.Slice(members, func(i, j int) bool {
		return members[i].CreatedAt.Before(members[j].CreatedAt)
	})
	return members
}

// Release returns a claimed item to pending after a retryable replay failure,
// keeping the spool so the reviewer can try again.
func (s *ReviewStore) Release(id string, lastErr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[id]
	if item == nil {
		return
	}
	item.processing = false
	item.LastError = lastErr
	_ = s.persistLocked(item)
}

// OpenBody reopens the spooled request body for reading.
func (s *ReviewStore) OpenBody(item *ReviewItem) (*os.File, error) {
	return os.Open(item.BodyFile)
}

func (s *ReviewStore) removeBodyLocked(item *ReviewItem) {
	if item.BodyFile == "" {
		return
	}
	if err := os.Remove(item.BodyFile); err != nil && !os.IsNotExist(err) {
		log.Printf("review store: cannot remove spool %s: %v", item.BodyFile, err)
	}
}

// purge deletes a pending item entirely (used when the body was never kept,
// e.g. oversize). Decided items are retained until the janitor's retention
// window passes.
func (s *ReviewStore) Purge(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.items[id]
	if item == nil {
		return
	}
	s.removeBodyLocked(item)
	delete(s.items, id)
	_ = os.Remove(filepath.Join(s.itemsDir, id+".json"))
}

func (s *ReviewStore) janitor() {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		cutoff := time.Now().Add(-s.retention)
		s.mu.Lock()
		var stale []string
		for id, item := range s.items {
			if item.Status == ReviewPending || item.processing {
				continue
			}
			if item.DecidedAt.Before(cutoff) {
				stale = append(stale, id)
			}
		}
		for _, id := range stale {
			item := s.items[id]
			s.removeBodyLocked(item)
			delete(s.items, id)
			_ = os.Remove(filepath.Join(s.itemsDir, id+".json"))
		}
		s.mu.Unlock()
		if len(stale) > 0 {
			log.Printf("review store: purged %d decided items", len(stale))
		}
	}
}

// SpoolBody streams r.Body into a new spool temp file, enforcing the size
// cap. It returns the finalize function (rename to the final spool path),
// a restore function that hands the spooled bytes back as r.Body for
// pass-through, and the temp path (so callers can inspect the bytes while
// deciding).
func (s *ReviewStore) SpoolBody(r *http.Request) (finalize func() (string, int64, error), restore func(), spoolPath string, overLimit bool, err error) {
	tmp, err := os.CreateTemp(s.filesDir, ".spool-*")
	if err != nil {
		return nil, nil, "", false, err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = tmp.Close(); _ = os.Remove(tmpPath) }

	n, err := io.Copy(tmp, io.LimitReader(r.Body, s.maxBody+1))
	if err != nil {
		cleanup()
		return nil, nil, "", false, err
	}
	if n > s.maxBody {
		cleanup()
		return nil, nil, "", true, nil
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, nil, "", false, err
	}

	finalize = func() (string, int64, error) {
		id, err := auth.RandomToken()
		if err != nil {
			_ = os.Remove(tmpPath)
			return "", 0, err
		}
		final := filepath.Join(s.filesDir, id)
		if err := os.Rename(tmpPath, final); err != nil {
			_ = os.Remove(tmpPath)
			return "", 0, err
		}
		return final, n, nil
	}
	restore = func() {
		f, ferr := os.Open(tmpPath)
		if ferr != nil {
			r.Body = http.NoBody
			return
		}
		// The reverse proxy closes the body after the round trip; make that
		// Close remove the spool so pass-through requests leave no litter.
		r.Body = newSelfDeletingBody(f, tmpPath)
	}
	return finalize, restore, tmpPath, false, nil
}

func (s *ReviewStore) bodyPath(id string) string {
	return filepath.Join(s.filesDir, id)
}

func (s *ReviewStore) String() string {
	return fmt.Sprintf("review_store(dir=%s items=%d)", s.dir, len(s.items))
}

// newSelfDeletingBody wraps a spool file so that closing it (which
// httputil.ReverseProxy does after the round trip) removes the file. This is
// what lets a pass-through request leave no spool litter behind.
func newSelfDeletingBody(f *os.File, path string) io.ReadCloser {
	return &selfDeletingBody{f: f, path: path}
}

type selfDeletingBody struct {
	f    *os.File
	path string
	done bool
}

func (b *selfDeletingBody) Read(p []byte) (int, error) { return b.f.Read(p) }

func (b *selfDeletingBody) Close() error {
	if b.done {
		return b.f.Close()
	}
	b.done = true
	err := b.f.Close()
	if rmErr := os.Remove(b.path); rmErr != nil && !os.IsNotExist(rmErr) && err == nil {
		err = rmErr
	}
	return err
}
