package bridge

import (
	"testing"
	"time"
)

func TestSchedulingComposesLimitsAcrossAppsAndProfiles(t *testing.T) {
	f := setup(t)
	shared := customFixture(t, f, "Shared profile", "shared")
	other := customFixture(t, f, "Other profile", "other")
	shared.MaxConcurrent = 2
	object(t, f.req("PUT", "/api/programs/"+shared.ID, f.origin, "", "", shared, true), 200)
	saveSettings(t, f, func(o *OwnerSettings) { o.MaxConcurrent = ptrInt(3) })

	const origin = "https://scheduling.example"
	createApp := func(name string, limit int) func(string, string) string {
		pair, token := f.pair(t, name, origin, name, true)
		lease := f.lease(t, origin, token)
		grantProgram(t, f, pair, shared, other)
		object(t, f.req("PATCH", "/api/pairings/"+pair, f.origin, "", "", map[string]any{
			"overrides": ConnectionOverrides{MaxConcurrent: limit},
		}, true), 200)
		p := f.a.state.Pairings[pair]
		p.Groups = []ActionGroup{{ID: "shared", Name: "Shared", Kind: "ai"}, {ID: "other", Name: "Other", Kind: "ai"}}
		p.Routing = Routing{Groups: map[string]ExecutionTarget{"shared": {Provider: shared.ID}, "other": {Provider: other.ID}}}
		return func(group, key string) string {
			return f.job(t, origin, token, lease, key, map[string]any{"kind": "action", "group": group, "prompt": "HANG"})
		}
	}
	appA := createApp("app-a", 1)
	appB := createApp("app-b", 3)
	appC := createApp("app-c", 0)
	first := appA("shared", "first-slot")
	appBlocked := appA("other", "app-blocked")
	second := appB("shared", "second-slot")
	profileBlocked := appB("shared", "profile-blocked")
	third := appC("other", "third-slot")
	deviceBlocked := appC("other", "device-blocked")
	assertStatus := func(id, want string) {
		t.Helper()
		f.a.mu.Lock()
		defer f.a.mu.Unlock()
		if got := findJob(&f.a.state, id).Status; got != want {
			t.Fatalf("job %s status = %s, want %s", id, got, want)
		}
	}
	f.tick(t)
	for _, id := range []string{first, second, third} {
		assertStatus(id, "running")
	}
	for _, id := range []string{appBlocked, profileBlocked, deviceBlocked} {
		assertStatus(id, "queued")
	}

	shared.MaxConcurrent = 1
	object(t, f.req("PUT", "/api/programs/"+shared.ID, f.origin, "", "", shared, true), 200)
	f.a.mu.Lock()
	body := settingsBody(f, func(o *OwnerSettings) { o.MaxConcurrent = ptrInt(0) })
	f.a.mu.Unlock()
	object(t, f.req("PATCH", "/api/settings", f.origin, "", "", body, true), 200)
	f.tick(t)
	for _, id := range []string{first, second, third, deviceBlocked} {
		assertStatus(id, "running")
	}
	assertStatus(appBlocked, "queued")
	assertStatus(profileBlocked, "queued")

	shared.MaxConcurrent = 0
	object(t, f.req("PUT", "/api/programs/"+shared.ID, f.origin, "", "", shared, true), 200)
	f.tick(t)
	assertStatus(profileBlocked, "running")
	assertStatus(appBlocked, "queued")
}

func TestQueueWaitStartsAfterApprovalAndUsesGlobalLimit(t *testing.T) {
	f := setup(t)
	if settings := ownerSettings(&State{}); *settings.MaxConcurrent != 4 || settings.MaximumQueueSeconds != 600 {
		t.Fatalf("legacy scheduling defaults: %+v", settings)
	}
	saveSettings(t, f, func(o *OwnerSettings) {
		o.MaxConcurrent = ptrInt(1)
		o.MaximumQueueSeconds = 2
	})
	const origin = "https://queue.example"
	pair, token := f.pair(t, "queue", origin, "owner", false)
	lease := f.lease(t, origin, token)
	first := f.job(t, origin, token, lease, "queue-first", nil)
	second := f.job(t, origin, token, lease, "queue-second", nil)
	f.now = f.now.Add(9 * time.Minute)
	f.a.leases[lease] = Lease{PairingID: pair, ExpiresAt: f.now.Add(LeaseTTL)}
	f.tick(t)
	if got := findJob(&f.a.state, second).Status; got != "awaiting_approval" {
		t.Fatalf("queue timeout applied to approval: %s", got)
	}
	for _, id := range []string{first, second} {
		object(t, f.req("POST", "/api/jobs/"+id+"/decision", f.origin, "", "", map[string]bool{"approve": true}, true), 200)
	}
	f.tick(t)
	if got := findJob(&f.a.state, second).Status; got != "queued" {
		t.Fatalf("queue wait included approval time: %s", got)
	}
	f.advance(t, 2*time.Second)
	job := findJob(&f.a.state, second)
	if job.Status != "timed_out" || job.Code != "queue_deadline_exceeded" || job.Error.Category != "timeout" || job.StartedAt != nil {
		t.Fatalf("wrong queue deadline result: %+v", job)
	}
}
