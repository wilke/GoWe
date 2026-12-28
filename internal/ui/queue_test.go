package ui

import (
	"net/http"
	"net/url"
	"testing"
)

// The queue controls are behind the cross-site check.
func TestAdminQueue_CrossSiteRefused(t *testing.T) {
	f := newSameOriginFixture(t, false)
	form := url.Values{"scope": {"server"}, "paused": {"true"}}
	if rec := f.do(http.MethodPost, "/admin/queue", form, map[string]string{"Origin": "https://evil.example"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site POST = %d, want 403", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/admin/queue", form, nil); rec.Code != http.StatusSeeOther {
		t.Errorf("same-site POST = %d, want 303", rec.Code)
	}
}
