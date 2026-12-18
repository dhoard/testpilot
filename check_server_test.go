package main

import (
	"net/http"
	"strings"
	"testing"
)

// Enterprise Server lists no runners until Actions is turned on, and check
// says where that is done.
func TestCheckServerWithoutActions(t *testing.T) {
	f := &fakeGitHub{hook: func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/actions/runners") {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		return false
	}}
	_, err := newGitHub(t, f).Check(t.Context())
	if err == nil || !strings.Contains(err.Error(), "until GitHub Actions is turned on in its Management Console") {
		t.Errorf("Check said %v", err)
	}
}
