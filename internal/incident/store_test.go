package incident

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// fakeS3 is an in-memory s3API for testing.
type fakeS3 struct {
	mu      sync.RWMutex
	objects map[string][]byte
}

func newFakeS3() *fakeS3 { return &fakeS3{objects: make(map[string][]byte)} }

func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	data, _ := io.ReadAll(in.Body)
	f.mu.Lock()
	f.objects[*in.Key] = data
	f.mu.Unlock()
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mu.RLock()
	data, ok := f.objects[*in.Key]
	f.mu.RUnlock()
	if !ok {
		return nil, &fakeNotFound{key: *in.Key}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(string(data)))}, nil
}

type fakeNotFound struct{ key string }

func (e *fakeNotFound) Error() string { return "NoSuchKey: " + e.key }

func newTestStore() (*S3Store, *fakeS3) {
	fs := newFakeS3()
	return NewS3Store(fs, "test-bucket", "test/"), fs
}

func TestWriteAndReadIncident(t *testing.T) {
	store, _ := newTestStore()
	ctx := context.Background()

	inc := &Incident{
		ID:          "inc-test-20260510-143000-abcd1234",
		MonitorName: "api-latency",
		FiredAt:     time.Now().UTC().Truncate(time.Second),
		Status:      StatusActive,
		Value:       "842ms",
		Message:     "p99 above threshold",
	}

	if err := store.WriteIncident(ctx, inc); err != nil {
		t.Fatalf("WriteIncident: %v", err)
	}

	got, err := store.ReadIncident(ctx, inc.ID)
	if err != nil {
		t.Fatalf("ReadIncident: %v", err)
	}
	if got.ID != inc.ID || got.MonitorName != inc.MonitorName {
		t.Errorf("read incident mismatch: got %+v", got)
	}
}

func TestAppendContent(t *testing.T) {
	store, fs := newTestStore()
	ctx := context.Background()

	inc := &Incident{ID: "inc-x", MonitorName: "x", FiredAt: time.Now(), Status: StatusActive}
	store.WriteIncident(ctx, inc)

	store.AppendContent(ctx, inc.ID, "chunk1")
	store.AppendContent(ctx, inc.ID, "chunk2")

	key := store.mdKey(inc.ID)
	fs.mu.RLock()
	content := string(fs.objects[key])
	fs.mu.RUnlock()

	if !strings.Contains(content, "chunk1") || !strings.Contains(content, "chunk2") {
		t.Errorf("expected appended content, got: %s", content)
	}
}

func TestListAndUpdateIndex(t *testing.T) {
	store, _ := newTestStore()
	ctx := context.Background()

	// Empty index
	idx, err := store.ListIncidents(ctx)
	if err != nil {
		t.Fatalf("ListIncidents on empty: %v", err)
	}
	if len(idx.Incidents) != 0 {
		t.Error("expected empty index")
	}

	sum := IncidentSummary{ID: "inc-1", MonitorName: "m1", FiredAt: time.Now(), Status: StatusActive}
	store.UpdateIndex(ctx, sum)

	idx, _ = store.ListIncidents(ctx)
	if len(idx.Incidents) != 1 || idx.Incidents[0].ID != "inc-1" {
		t.Errorf("expected 1 incident, got %+v", idx.Incidents)
	}

	// Update existing entry in place.
	sum.MonitorName = "m1-updated"
	store.UpdateIndex(ctx, sum)
	idx, _ = store.ListIncidents(ctx)
	if len(idx.Incidents) != 1 || idx.Incidents[0].MonitorName != "m1-updated" {
		t.Error("expected updated incident summary")
	}
}

func TestUpdateIndexPrunesOlderThanFourWeeks(t *testing.T) {
	store, _ := newTestStore()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	ctx := context.Background()

	oldResolvedAt := now.Add(-29 * 24 * time.Hour)
	recentResolvedAt := now.Add(-27 * 24 * time.Hour)
	longRunningResolvedAt := now.Add(-2 * 24 * time.Hour)

	entries := []IncidentSummary{
		// Resolved 29d ago -> should be pruned.
		{
			ID:          "inc-old-resolved",
			MonitorName: "m1",
			FiredAt:     now.Add(-30 * 24 * time.Hour),
			ResolvedAt:  &oldResolvedAt,
			Status:      StatusResolved,
		},
		// Resolved without ResolvedAt, fired 30d ago -> should be pruned.
		{
			ID:          "inc-old-resolved-nil",
			MonitorName: "m1",
			FiredAt:     now.Add(-30 * 24 * time.Hour),
			Status:      StatusResolved,
		},
		// Active incident fired 40d ago -> must be kept.
		{
			ID:          "inc-old-active",
			MonitorName: "m2",
			FiredAt:     now.Add(-40 * 24 * time.Hour),
			Status:      StatusActive,
		},
		// Fired 35d ago but resolved 2d ago -> must be kept (ResolvedAt within 4w).
		{
			ID:          "inc-long-running-recent-resolve",
			MonitorName: "m3",
			FiredAt:     now.Add(-35 * 24 * time.Hour),
			ResolvedAt:  &longRunningResolvedAt,
			Status:      StatusResolved,
		},
		// Resolved 27d ago -> must be kept.
		{
			ID:          "inc-recent-resolved",
			MonitorName: "m4",
			FiredAt:     now.Add(-27*24*time.Hour - time.Hour),
			ResolvedAt:  &recentResolvedAt,
			Status:      StatusResolved,
		},
	}

	for _, e := range entries {
		if err := store.UpdateIndex(ctx, e); err != nil {
			t.Fatalf("UpdateIndex(%s): %v", e.ID, err)
		}
	}

	idx, err := store.ListIncidents(ctx)
	if err != nil {
		t.Fatalf("ListIncidents: %v", err)
	}

	got := make(map[string]bool, len(idx.Incidents))
	for _, inc := range idx.Incidents {
		got[inc.ID] = true
	}

	for _, want := range []string{"inc-old-active", "inc-long-running-recent-resolve", "inc-recent-resolved"} {
		if !got[want] {
			t.Errorf("expected %s to be retained, got %+v", want, idx.Incidents)
		}
	}
	for _, dropped := range []string{"inc-old-resolved", "inc-old-resolved-nil"} {
		if got[dropped] {
			t.Errorf("expected %s to be pruned, got %+v", dropped, idx.Incidents)
		}
	}
}
