package main

import (
	"crypto/tls"
	"errors"
	"io"
	stdlog "log"
	nethttp "net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestErrorString(t *testing.T) {
	var tests = []struct {
		name   string
		err    error
		expect string
	}{
		{name: "nil error", err: nil, expect: ""},
		{name: "non-nil error", err: errors.New("something failed"), expect: "something failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ErrorString(tt.err)
			if result != tt.expect {
				t.Errorf("got %q, want %q", result, tt.expect)
			}
		})
	}
}

func TestParseMinInterval(t *testing.T) {
	var tests = []struct {
		raw     string
		expect  time.Duration
		wantErr bool
	}{
		{raw: "", expect: 0},
		{raw: "0", expect: 0},
		{raw: "30s", expect: 30 * time.Second},
		{raw: "1h", expect: time.Hour},
		{raw: "soon", wantErr: true},
		{raw: "-1m", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := parseMinInterval(tt.raw)
			if (err != nil) != tt.wantErr || got != tt.expect {
				t.Errorf("got %v, %v; want %v, error %v", got, err, tt.expect, tt.wantErr)
			}
		})
	}
}

func TestParseSkipSSLValidation(t *testing.T) {
	var tests = []struct {
		raw     string
		expect  bool
		wantErr bool
	}{
		{raw: "", expect: false},
		{raw: "false", expect: false},
		{raw: "true", expect: true},
		{raw: " true ", expect: true},
		{raw: "yes", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := parseSkipSSLValidation(tt.raw)
			if (err != nil) != tt.wantErr || got != tt.expect {
				t.Errorf("got %v, %v; want %v, error %v", got, err, tt.expect, tt.wantErr)
			}
		})
	}
}

// The CF API's certificate is verified unless the operator asks to skip it,
// and skipping it does not reach the scheduled calls, which use the default
// client.
func TestCFConfigVerifiesTheCertificate(t *testing.T) {
	api := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"links":{"login":{"href":"https://login.example.com"},"uaa":{"href":"https://uaa.example.com"}}}`))
	}))
	api.Config.ErrorLog = stdlog.New(io.Discard, "", 0) // refused handshakes
	api.StartTLS()
	defer api.Close()

	var refused *tls.CertificateVerificationError
	if _, err := cfConfig(api.URL, "id", "secret", false); !errors.As(err, &refused) {
		t.Errorf("a self-signed CF API gave %v, want a certificate verification error", err)
	}

	if _, err := cfConfig(api.URL, "id", "secret", true); err != nil {
		t.Errorf("skipping verification gave %v", err)
	}

	response, err := (&nethttp.Client{}).Get(api.URL)
	if err == nil {
		response.Body.Close()
	}
	if !errors.As(err, &refused) {
		t.Errorf("a default client got %v, want a certificate verification error", err)
	}
}
