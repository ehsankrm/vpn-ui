package job

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPostExternalTrafficInformAcceptsSuccessfulResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json; charset=UTF-8" {
			t.Errorf("Content-Type = %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	if err := postExternalTrafficInform(server.URL, []byte(`{"ok":true}`), time.Second); err != nil {
		t.Fatalf("successful response returned error: %v", err)
	}
}

func TestPostExternalTrafficInformRejectsNon2xxResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	if err := postExternalTrafficInform(server.URL, []byte(`{}`), time.Second); err == nil {
		t.Fatal("expected non-2xx response to be reported")
	}
}

func TestPostExternalTrafficInformTimesOut(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	started := time.Now()
	err := postExternalTrafficInform(server.URL, []byte(`{}`), 20*time.Millisecond)
	if err == nil {
		t.Fatal("expected request timeout")
	}
	if elapsed := time.Since(started); elapsed > 120*time.Millisecond {
		t.Fatalf("timeout took %s; expected prompt cancellation", elapsed)
	}
}
