package cf

import (
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudfoundry-community/ocf-scheduler/logger"
)

// startUAA serves the userinfo endpoint with a self-signed certificate and
// points UAA_ENDPOINT at it.
func startUAA(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"user-guid","user_name":"someone"}`))
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Setenv("UAA_ENDPOINT", server.URL)
	return server
}

func TestUAAIdentityVerifiesTheCertificate(t *testing.T) {
	startUAA(t)

	who, err := uaaIdentity(false)("a-token")
	var refused *tls.CertificateVerificationError
	if !errors.As(err, &refused) {
		t.Errorf("got %+v and error %v from a self-signed UAA, want a certificate verification error", who, err)
	}
}

func TestNewAuthServiceSkipsVerificationOnlyWhenAsked(t *testing.T) {
	startUAA(t)

	// The token is no JWT, so a check that reaches UAA fails after it.
	for skip, want := range map[bool]string{false: "certificate", true: "invalid token format"} {
		err := NewAuthService(nil, logger.New(), skip).Verify("Bearer a-token")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("skipping %v gave %v, want an error about %q", skip, err, want)
		}
	}
}

// Checking a token must not change how the rest of the process verifies
// certificates: the scheduled calls send their Authorization header through
// http.DefaultTransport.
func TestUAAIdentityLeavesTheDefaultTransportAlone(t *testing.T) {
	server := startUAA(t)
	identify := uaaIdentity(true)

	// Requests check tokens concurrently; the race detector covers the
	// transport they share.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			who, err := identify("a-token")
			if err != nil {
				t.Errorf("identify: %v", err)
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
