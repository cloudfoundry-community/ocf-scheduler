package cf

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Checking a token must not change how the rest of the process verifies
// certificates: the scheduled calls send their Authorization header through
// http.DefaultTransport.
func TestUAAIdentityLeavesTheDefaultTransportAlone(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"user-guid","user_name":"someone"}`))
	}))
	defer server.Close()
	t.Setenv("UAA_ENDPOINT", server.URL)

	// Requests check tokens concurrently; the race detector covers the
	// transport they share.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			who, err := uaaIdentity("a-token")
			if err != nil {
				t.Errorf("uaaIdentity: %v", err)
				return
			}
			if who.UserGUID != "user-guid" || who.Username != "someone" {
				t.Errorf("identity is %+v, want user-guid and someone", who)
			}
		})
	}
	wg.Wait()

	response, err := (&http.Client{}).Get(server.URL)
	if err == nil {
		response.Body.Close()
		t.Fatal("a default client accepted a self-signed certificate after a token check")
	}
	var refused *tls.CertificateVerificationError
	if !errors.As(err, &refused) {
		t.Errorf("a default client failed with %v, want a certificate verification error", err)
	}
}
