package scheduler

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/me/gowe/pkg/staging"
)

// A ws:// input whose last path segment is not a plain file name is not
// pre-staged: no request is made, the input stays as given and pre-staging
// does not complete.
func TestPrestageWorkspaceInputs_RefusesNonPlainName(t *testing.T) {
	var requests int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	for _, loc := range []string{"ws:///user@bvbrc/home/..", "ws:///user@bvbrc/home/.", "ws:///"} {
		t.Run(loc, func(t *testing.T) {
			l, st := testSetup(t)
			l.SetWorkspaceStager(staging.NewWorkspaceStager(staging.WorkspaceConfig{
				WorkspaceURL: ts.URL,
				Timeout:      5 * time.Second,
				MaxRetries:   1,
			}, slog.Default()))
			ctx := context.Background()
			subID := seedStuckRunningSubmission(t, st)
			inputs := map[string]any{"reads": map[string]any{"class": "File", "location": loc}}
			if err := st.UpdateSubmissionInputs(ctx, subID, inputs); err != nil {
				t.Fatal(err)
			}
			atomic.StoreInt32(&requests, 0)

			if err := l.Tick(ctx); err != nil {
				t.Fatalf("tick: %v", err)
			}
			if n := atomic.LoadInt32(&requests); n != 0 {
				t.Errorf("workspace requests = %d, want none", n)
			}
			sub, err := st.GetSubmission(ctx, subID)
			if err != nil {
				t.Fatal(err)
			}
			if sub.PrestageCompletedAt != nil {
				t.Error("pre-staging completed, want it refused")
			}
			reads, _ := sub.Inputs["reads"].(map[string]any)
			if got, _ := reads["location"].(string); got != loc {
				t.Errorf("location = %q, want %q unchanged", got, loc)
			}
		})
	}
}
