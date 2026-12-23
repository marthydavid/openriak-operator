package riak

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr/funcr"
	"k8s.io/client-go/rest"

	"github.com/go-logr/logr"
)

// recordingServer answers every request with status and records method and URL.
func recordingServer(t *testing.T, status int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reqs = append(reqs, r.Method+" "+r.URL.String())
		http.Error(w, "refused", status)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), reqs...)
	}
}

func TestPodExec_webSocketFirstThenLoggedSPDYFallback(t *testing.T) {
	srv, requests := recordingServer(t, http.StatusForbidden)
	var logged strings.Builder
	log := funcr.New(func(_, args string) { logged.WriteString(args) }, funcr.Options{})

	e := NewExecutor(log, &rest.Config{Host: srv.URL})
	if _, err := e.ExecuteRiakAdmin(context.Background(), "ns", "pod-0", "riak", "member-status"); err == nil {
		t.Fatal("expected an error from a server that refuses exec")
	}

	got := requests()
	if len(got) != 2 {
		t.Fatalf("expected a WebSocket and a SPDY request, got %v", got)
	}
	for i, method := range []string{"GET", "POST"} {
		if !strings.HasPrefix(got[i], method+" /api/v1/namespaces/ns/pods/pod-0/exec?") {
			t.Errorf("request %d: want %s on the pod's exec subresource, got %q", i, method, got[i])
		}
		for _, want := range []string{"container=riak", "command=member-status", "stdout=true", "stderr=true"} {
			if !strings.Contains(got[i], want) {
				t.Errorf("request %d: %q lacks %q", i, got[i], want)
			}
		}
	}
	if !strings.Contains(logged.String(), "falling back to SPDY") {
		t.Errorf("the fallback was not logged: %q", logged.String())
	}
}

func TestPodExec_withoutConfigFails(t *testing.T) {
	_, err := NewExecutor(logr.Discard(), nil).GetStatus(context.Background(), "ns", "pod-0", "riak")
	if err == nil || !strings.Contains(err.Error(), "no Kubernetes client configuration") {
		t.Fatalf("expected a missing-configuration error, got %v", err)
	}
}
