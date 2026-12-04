package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/99apps-id/termixgo/internal/dohnet"
)

// useFakeDoH points the resolver at one answer table keyed by record type.
func useFakeDoH(t *testing.T, answers map[string]string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-json")
		body, ok := answers[r.URL.Query().Get("type")]
		if !ok {
			http.Error(w, "no", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	old := dohnet.EndpointList
	dohnet.EndpointList = func() []string { return []string{server.URL} }
	t.Cleanup(func() { dohnet.EndpointList = old })
}

func TestPublicOverDoHOnlyOverrulesWhenEveryAnswerIsPublic(t *testing.T) {
	ctx := context.Background()

	useFakeDoH(t, map[string]string{"A": `{"Status":0,"Answer":[{"type":1,"TTL":60,"data":"203.0.113.10"}]}`, "AAAA": `{"Status":0}`})
	if !publicOverDoH(ctx, "pub-only.dns64.test") {
		t.Errorf("a name DoH puts on a public address is public, whatever the system resolver said")
	}

	useFakeDoH(t, map[string]string{"A": `{"Status":0,"Answer":[{"type":1,"TTL":60,"data":"203.0.113.11"},{"type":1,"TTL":60,"data":"10.0.0.5"}]}`, "AAAA": `{"Status":0}`})
	if publicOverDoH(ctx, "mixed.dns64.test") {
		t.Errorf("one private address in the DoH answer keeps the host private")
	}

	useFakeDoH(t, map[string]string{"A": `{"Status":0,"Answer":[{"type":1,"TTL":60,"data":"169.254.169.254"}]}`, "AAAA": `{"Status":0}`})
	if publicOverDoH(ctx, "metadata.dns64.test") {
		t.Errorf("a metadata address must never be overruled into public")
	}

	useFakeDoH(t, map[string]string{"A": `{"Status":3}`})
	if publicOverDoH(ctx, "unknown.dns64.test") {
		t.Errorf("a name DoH does not know keeps the system verdict")
	}
}

func TestPublicOverDoHKeepsNamesThatAreLocalBySpelling(t *testing.T) {
	useFakeDoH(t, map[string]string{"A": `{"Status":0,"Answer":[{"type":1,"TTL":60,"data":"203.0.113.12"}]}`, "AAAA": `{"Status":0}`})
	for _, host := range []string{"localhost", "app.localhost", "printer.local", "db.internal", "127.0.0.1", "[::1]", ""} {
		if publicOverDoH(context.Background(), host) {
			t.Errorf("publicOverDoH(%q) must stay false", host)
		}
	}
}

// A hop of a pinned fetch may be judged by DoH, an unpinned one may not.
func TestFetchRedirectRefusesPrivateHopUnlessThePinnedFetchVouchesForIt(t *testing.T) {
	request, _ := http.NewRequest(http.MethodGet, "http://printer.local/", nil)
	if err := fetchClient.CheckRedirect(request, []*http.Request{{}}); err == nil {
		t.Errorf("a redirect to a private name must be refused")
	}
	pinned := request.WithContext(dohnet.WithPinned(context.Background()))
	if err := fetchClient.CheckRedirect(pinned, []*http.Request{{}}); err == nil {
		t.Errorf("DoH cannot vouch for a name that is local by spelling, even when pinned")
	}
}
