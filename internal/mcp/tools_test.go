package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mfeldheim/klyra/internal/incident"
)

type fakeIncidentStore struct {
	entries []incident.IncidentSummary
}

func (f *fakeIncidentStore) ListIncidents(context.Context) (incident.Index, error) {
	return incident.Index{Incidents: append([]incident.IncidentSummary(nil), f.entries...)}, nil
}
func (f *fakeIncidentStore) ReadIncident(context.Context, string) (*incident.Incident, error) {
	return nil, nil
}
func (f *fakeIncidentStore) ReadContent(context.Context, string) (string, error) {
	return "", nil
}
func (f *fakeIncidentStore) WriteIncident(context.Context, *incident.Incident) error {
	return nil
}
func (f *fakeIncidentStore) AppendContent(context.Context, string, string) error {
	return nil
}
func (f *fakeIncidentStore) UpdateIndex(context.Context, incident.IncidentSummary) error {
	return nil
}

func TestListIncidentsTimeWindow(t *testing.T) {
	now := time.Now().UTC()
	recentResolved := now.Add(-2 * time.Hour)
	oldResolved := now.Add(-48 * time.Hour)

	store := &fakeIncidentStore{
		entries: []incident.IncidentSummary{
			{ID: "old", MonitorName: "m1", FiredAt: now.Add(-50 * time.Hour), ResolvedAt: &oldResolved, Status: "resolved"},
			{ID: "recent", MonitorName: "m2", FiredAt: now.Add(-3 * time.Hour), ResolvedAt: &recentResolved, Status: "resolved"},
			{ID: "active-old", MonitorName: "m3", FiredAt: now.Add(-72 * time.Hour), Status: "firing"},
		},
	}

	tools := BuildTools(Deps{Incidents: store})
	var listTool Tool
	for _, tl := range tools {
		if tl.Name == "klyra_list_incidents" {
			listTool = tl
		}
	}
	if listTool.Name == "" {
		t.Fatal("klyra_list_incidents tool not registered")
	}

	// Default: last 24h + active incidents -> recent & active-old, not old
	out, isErr := listTool.Call(context.Background(), nil)
	if isErr {
		t.Fatalf("unexpected error: %s", out)
	}
	var res struct {
		Incidents []incident.IncidentSummary `json:"incidents"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(res.Incidents) != 2 {
		t.Fatalf("got %d incidents (%v), want 2", len(res.Incidents), res.Incidents)
	}
	if res.Incidents[0].ID != "recent" || res.Incidents[1].ID != "active-old" {
		t.Errorf("unexpected order/set: %+v", res.Incidents)
	}

	// 7d window -> all 3
	out7d, isErr := listTool.Call(context.Background(), json.RawMessage(`{"since":"7d"}`))
	if isErr {
		t.Fatalf("unexpected error for 7d: %s", out7d)
	}
	if err := json.Unmarshal([]byte(out7d), &res); err != nil {
		t.Fatalf("unmarshal 7d: %v", err)
	}
	if len(res.Incidents) != 3 {
		t.Fatalf("got %d incidents for 7d, want 3", len(res.Incidents))
	}
}
