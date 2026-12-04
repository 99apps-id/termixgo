package dohnet

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRetryViaDoHRecognisesATLSHandshakeTimeout(t *testing.T) {
	handshake := errors.New("Get \"https://x.test/\": net/http: TLS handshake timeout")
	get, _ := http.NewRequest(http.MethodGet, "https://x.test/", nil)
	if !retryViaDoH(get, handshake) {
		t.Errorf("a GET that never finished its handshake must be retried over DoH")
	}

	post, _ := http.NewRequest(http.MethodPost, "https://x.test/", strings.NewReader("{}"))
	if !retryViaDoH(post, handshake) {
		t.Errorf("a POST whose handshake timed out never reached the server and can be redone")
	}

	noRewind, _ := http.NewRequest(http.MethodPost, "https://x.test/", io.NopCloser(strings.NewReader("{}")))
	if retryViaDoH(noRewind, handshake) {
		t.Errorf("a body that cannot be rewound must not be sent twice")
	}

	readTimeout := errors.New("read tcp 1.2.3.4:5->6.7.8.9:443: i/o timeout")
	if !retryViaDoH(get, readTimeout) {
		t.Errorf("a GET that timed out reading is safe to redo")
	}
	if retryViaDoH(post, readTimeout) {
		t.Errorf("a POST that may have been received must not be redone after a read timeout")
	}
}

type countingTripper struct{ calls int }

func (c *countingTripper) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return &http.Response{StatusCode: 200, Body: http.NoBody, Request: nil}, nil
}

func TestPinnedContextGoesStraightToTheDoHTransport(t *testing.T) {
	base, pinned := &countingTripper{}, &countingTripper{}
	transport := &retryTransport{base: base, pinned: pinned}

	plain, _ := http.NewRequest(http.MethodGet, "https://x.test/", nil)
	if _, err := transport.RoundTrip(plain); err != nil {
		t.Fatal(err)
	}
	if base.calls != 1 || pinned.calls != 0 {
		t.Fatalf("a plain request uses the system route: base=%d pinned=%d", base.calls, pinned.calls)
	}

	ctx := WithPinned(context.Background())
	if !IsPinned(ctx) || IsPinned(context.Background()) {
		t.Fatalf("IsPinned must follow WithPinned")
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://x.test/", nil)
	if _, err := transport.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if base.calls != 1 || pinned.calls != 1 {
		t.Fatalf("a pinned request must never touch the system route: base=%d pinned=%d", base.calls, pinned.calls)
	}
}

type scriptedTripper struct {
	calls int
	err   error
}

func (s *scriptedTripper) RoundTrip(*http.Request) (*http.Response, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

func resetBadHosts(t *testing.T) {
	t.Helper()
	badHostMu.Lock()
	badHosts = map[string]time.Time{}
	badHostMu.Unlock()
	t.Cleanup(func() {
		badHostMu.Lock()
		badHosts = map[string]time.Time{}
		badHostMu.Unlock()
	})
}

func TestRetryViaDoHRecognisesTheWindowsResetMessage(t *testing.T) {
	get, _ := http.NewRequest(http.MethodGet, "https://x.test/", nil)
	reset := errors.New("wsarecv: An existing connection was forcibly closed by the remote host.")
	if !retryViaDoH(get, reset) {
		t.Errorf("the Windows spelling of a reset must trigger the DoH retry")
	}
}

func TestAHostThatNeededDoHGoesStraightToDoHNextTime(t *testing.T) {
	resetBadHosts(t)
	base := &scriptedTripper{err: errors.New("tls: failed to verify certificate: x509: certificate has expired")}
	pinned := &scriptedTripper{}
	transport := &retryTransport{base: base, pinned: pinned}
	newRequest := func() *http.Request {
		r, _ := http.NewRequest(http.MethodGet, "https://poisoned.test/", nil)
		return r
	}

	if _, err := transport.RoundTrip(newRequest()); err != nil {
		t.Fatalf("first request should be rescued by DoH: %v", err)
	}
	if base.calls != 1 || pinned.calls != 1 {
		t.Fatalf("first request tries the system route then DoH: base=%d pinned=%d", base.calls, pinned.calls)
	}

	if _, err := transport.RoundTrip(newRequest()); err != nil {
		t.Fatal(err)
	}
	if base.calls != 1 || pinned.calls != 2 {
		t.Fatalf("the second request must skip the system route: base=%d pinned=%d", base.calls, pinned.calls)
	}

	other, _ := http.NewRequest(http.MethodGet, "https://fine.test/", nil)
	if _, err := transport.RoundTrip(other); err != nil {
		t.Fatal(err)
	}
	if base.calls != 2 {
		t.Fatalf("a different host must still start on the system route: base=%d", base.calls)
	}
}

func TestADoHFailureOnAKnownHostFallsBackToTheSystemRoute(t *testing.T) {
	resetBadHosts(t)
	markBadHost("flaky.test")
	base := &scriptedTripper{}
	pinned := &scriptedTripper{err: errors.New("doh route is down")}
	transport := &retryTransport{base: base, pinned: pinned}
	req, _ := http.NewRequest(http.MethodGet, "https://flaky.test/", nil)
	if _, err := transport.RoundTrip(req); err != nil {
		t.Fatalf("the system route should answer once DoH fails: %v", err)
	}
	if knownBadHost("flaky.test") {
		t.Errorf("a host whose DoH route failed must be forgotten")
	}
}

func TestAKnownBadHostExpires(t *testing.T) {
	resetBadHosts(t)
	badHostMu.Lock()
	badHosts["old.test"] = time.Now().Add(-time.Second)
	badHostMu.Unlock()
	if knownBadHost("old.test") {
		t.Errorf("an expired entry must not route the host to DoH")
	}
}

func TestARequestWithABodyNeverTakesTheShortcut(t *testing.T) {
	resetBadHosts(t)
	markBadHost("api.test")
	base := &scriptedTripper{}
	pinned := &scriptedTripper{}
	transport := &retryTransport{base: base, pinned: pinned}
	req, _ := http.NewRequest(http.MethodPost, "https://api.test/", strings.NewReader("{}"))
	if _, err := transport.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if pinned.calls != 0 || base.calls != 1 {
		t.Fatalf("a body request keeps the normal path: base=%d pinned=%d", base.calls, pinned.calls)
	}
}
