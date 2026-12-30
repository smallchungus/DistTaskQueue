//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/smallchungus/disttaskqueue/internal/api"
	"github.com/smallchungus/disttaskqueue/internal/queue"
	"github.com/smallchungus/disttaskqueue/internal/store"
	"github.com/smallchungus/disttaskqueue/internal/testutil"
)

type gmailSync struct {
	Healthy           bool       `json:"healthy"`
	LastPollSuccess   *time.Time `json:"last_poll_success"`
	LastEmailArchived *time.Time `json:"last_email_archived"`
}

func startStatsServer(t *testing.T, syncStaleAfter time.Duration) (*store.Store, string) {
	t.Helper()
	pool := testutil.StartPostgres(t)
	if err := store.Migrate(context.Background(), pool.Config().ConnString()); err != nil {
		t.Fatal(err)
	}
	s := store.New(pool)
	redisCli := testutil.StartRedis(t)

	srv := httptest.NewServer(api.NewRouter(api.Config{
		Store:          s,
		Queue:          queue.New(redisCli),
		Redis:          redisCli,
		SyncStaleAfter: syncStaleAfter,
	}))
	t.Cleanup(srv.Close)
	return s, srv.URL
}

func getGmailSync(t *testing.T, baseURL string) gmailSync {
	t.Helper()
	resp, err := http.Get(baseURL + "/api/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d", resp.StatusCode)
	}

	var body struct {
		GmailSync *gmailSync `json:"gmail_sync"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.GmailSync == nil {
		t.Fatal("gmail_sync missing from /api/stats")
	}
	return *body.GmailSync
}

func TestStats_GmailSyncHealth(t *testing.T) {
	cases := []struct {
		name        string
		synced      bool
		pollAge     time.Duration
		wantHealthy bool
	}{
		{name: "never synced", synced: false, wantHealthy: false},
		{name: "fresh poll", synced: true, pollAge: 0, wantHealthy: true},
		{name: "stale poll", synced: true, pollAge: 10 * time.Minute, wantHealthy: false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			s, baseURL := startStatsServer(t, 5*time.Minute)

			if c.synced {
				u, err := s.CreateUser(ctx, "sync@example.com")
				if err != nil {
					t.Fatal(err)
				}
				if err := s.SetGmailSyncState(ctx, u.ID, "1"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.PoolForTest().Exec(ctx,
					`UPDATE gmail_sync_state SET updated_at = now() - make_interval(secs => $1)`,
					c.pollAge.Seconds()); err != nil {
					t.Fatal(err)
				}
			}

			got := getGmailSync(t, baseURL)

			if got.Healthy != c.wantHealthy {
				t.Fatalf("healthy: got %v, want %v", got.Healthy, c.wantHealthy)
			}
			if !c.synced {
				if got.LastPollSuccess != nil {
					t.Fatalf("last_poll_success: got %v, want absent", *got.LastPollSuccess)
				}
				return
			}
			if got.LastPollSuccess == nil {
				t.Fatal("last_poll_success: absent, want present")
			}
			if drift := time.Since(*got.LastPollSuccess) - c.pollAge; drift < -time.Minute || drift > time.Minute {
				t.Fatalf("last_poll_success: got %v, want about %v ago", *got.LastPollSuccess, c.pollAge)
			}
		})
	}
}

func TestStats_LastEmailArchivedAbsentUntilUploadDone(t *testing.T) {
	ctx := context.Background()
	s, baseURL := startStatsServer(t, 5*time.Minute)

	u, err := s.CreateUser(ctx, "archive@example.com")
	if err != nil {
		t.Fatal(err)
	}
	msgID := "msg-pending"
	if _, err := s.EnqueueJob(ctx, store.NewJob{Stage: "upload", UserID: &u.ID, GmailMessageID: &msgID}); err != nil {
		t.Fatal(err)
	}

	got := getGmailSync(t, baseURL)

	if got.LastEmailArchived != nil {
		t.Fatalf("last_email_archived: got %v, want absent", *got.LastEmailArchived)
	}
}

func TestStats_LastEmailArchivedIgnoresSyntheticJobs(t *testing.T) {
	ctx := context.Background()
	s, baseURL := startStatsServer(t, 5*time.Minute)

	u, err := s.CreateUser(ctx, "archive@example.com")
	if err != nil {
		t.Fatal(err)
	}
	archivedMsgID := "msg-archived"
	archived, err := s.EnqueueJob(ctx, store.NewJob{Stage: "upload", UserID: &u.ID, GmailMessageID: &archivedMsgID})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDone(ctx, archived.ID); err != nil {
		t.Fatal(err)
	}
	syntheticMsgID := "msg-synthetic"
	synthetic, err := s.EnqueueJob(ctx, store.NewJob{Stage: "upload", GmailMessageID: &syntheticMsgID, IsSynthetic: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDone(ctx, synthetic.ID); err != nil {
		t.Fatal(err)
	}
	done, err := s.GetJob(ctx, archived.ID)
	if err != nil {
		t.Fatal(err)
	}

	got := getGmailSync(t, baseURL)

	if got.LastEmailArchived == nil {
		t.Fatal("last_email_archived: absent, want present")
	}
	if !got.LastEmailArchived.Equal(*done.CompletedAt) {
		t.Fatalf("last_email_archived: got %v, want %v", *got.LastEmailArchived, *done.CompletedAt)
	}
}
