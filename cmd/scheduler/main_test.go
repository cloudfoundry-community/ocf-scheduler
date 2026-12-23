package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	stdlog "log"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
	"github.com/cloudfoundry-community/ocf-scheduler/logger"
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

// recordingLog keeps what is logged at every level that a start can reach.
type recordingLog struct {
	core.LogService
	lines []string
}

func (l *recordingLog) Info(_, message string)  { l.lines = append(l.lines, "info "+message) }
func (l *recordingLog) Warn(_, message string)  { l.lines = append(l.lines, "warn "+message) }
func (l *recordingLog) Error(_, message string) { l.lines = append(l.lines, "error "+message) }

// startCF serves both the CF API root and UAA's userinfo with a self-signed
// certificate. No token it is asked about is valid when refuse is set.
func startCF(t *testing.T, refuse bool) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if refuse && r.URL.Path != "/" {
			w.WriteHeader(nethttp.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"user-guid","links":{"login":{"href":"` + server.URL + `"},"uaa":{"href":"` + server.URL + `"}}}`))
	}))
	server.Config.ErrorLog = stdlog.New(io.Discard, "", 0) // refused handshakes
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func cfEnv(cfEndpoint, uaaEndpoint, skip string) func(string) string {
	return func(name string) string {
		return map[string]string{
			"CLIENT_ID":                     "id",
			"CLIENT_SECRET":                 "client-secret",
			"CF_ENDPOINT":                   cfEndpoint,
			"UAA_ENDPOINT":                  uaaEndpoint,
			"SCHEDULER_SKIP_SSL_VALIDATION": skip,
		}[name]
	}
}

// SCHEDULER_SKIP_SSL_VALIDATION reaches both the CF client and the check of
// users' tokens, and the log says what skipping puts at risk.
func TestConnectCFPassesTheSkipSetting(t *testing.T) {
	server := startCF(t, false)

	log := &recordingLog{LogService: logger.New()}
	var refused *tls.CertificateVerificationError
	if _, _, err := connectCF(cfEnv(server.URL, server.URL, ""), log); !errors.As(err, &refused) {
		t.Errorf("a self-signed CF API gave %v, want a certificate verification error", err)
	}
	if logged := strings.Join(log.lines, "\n"); strings.Contains(logged, "warn") {
		t.Errorf("verifying warned:\n%s", logged)
	}

	_, auth, err := connectCF(cfEnv(server.URL, server.URL, "true"), log)
	if err != nil {
		t.Fatalf("skipping verification gave %v", err)
	}
	// The token is no JWT, so a check that reaches UAA fails after it.
	if err := auth.Verify("Bearer a-token"); err == nil || !strings.Contains(err.Error(), "invalid token format") {
		t.Errorf("checking a token gave %v, want it to get past UAA", err)
	}
	logged := strings.Join(log.lines, "\n")
	for _, want := range []string{"warn SCHEDULER_SKIP_SSL_VALIDATION is true", "client secret", "tokens"} {
		if !strings.Contains(logged, want) {
			t.Errorf("the log does not mention %q:\n%s", want, logged)
		}
	}

	if _, _, err := connectCF(cfEnv(server.URL, server.URL, "yes"), log); err == nil || !strings.Contains(err.Error(), "must be true or false") {
		t.Errorf("an invalid setting gave %v", err)
	}
}

// A user name and password in an address have no use, and must not reach the
// log or an error.
func TestConnectCFKeepsPasswordsOutOfTheLog(t *testing.T) {
	server := startCF(t, true)
	withPassword := strings.Replace(server.URL, "https://", "https://admin:hunter2@", 1)

	log := &recordingLog{LogService: logger.New()}
	_, auth, err := connectCF(cfEnv(withPassword, withPassword, "true"), log)
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.Verify("Bearer a-token"); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a refused token gave %v, want an error without the password", err)
	}

	// None of these parses, and the parser quotes what it was given.
	for _, bad := range []string{"https://admin:hunter2@bad host", "https://admin:hunter2/@example.com", "://admin:hunter2@example.com",
		"https:/admin:hunter2@example.com", "admin:hunter2://example.com", "https://admin:5/hunter2@example.com"} {
		for name, env := range map[string]func(string) string{
			"CF_ENDPOINT":  cfEnv(bad, server.URL, "true"),
			"UAA_ENDPOINT": cfEnv(server.URL, bad, "true"),
		} {
			if _, _, err := connectCF(env, log); err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%s gave %v, want an error that names only the setting", name, bad, err)
			}
		}
	}

	logged := strings.Join(log.lines, "\n")
	if strings.Contains(logged, "hunter2") {
		t.Errorf("the log holds the password:\n%s", logged)
	}
	for _, name := range []string{"CF_ENDPOINT", "UAA_ENDPOINT"} {
		if !strings.Contains(logged, "warn the user name and password in "+name+" are ignored") {
			t.Errorf("no warning about the password in %s:\n%s", name, logged)
		}
	}
}

// Without https, tokens travel unencrypted.
func TestCleanEndpoint(t *testing.T) {
	tests := []struct{ raw, want, wantWarning string }{
		{raw: "https://uaa.example.com", want: "https://uaa.example.com"},
		{raw: "https://uaa.example.com:8443/path", want: "https://uaa.example.com:8443/path"},
		{raw: " https://uaa.example.com\n", want: "https://uaa.example.com"},
		{raw: "uaa.example.com", want: "uaa.example.com"}, // the UAA client takes this for https
		{raw: "http://uaa.example.com", want: "http://uaa.example.com", wantWarning: "take the client secret"},
		{raw: "HTTP://uaa.example.com", want: "http://uaa.example.com", wantWarning: "does not use https"},
		{raw: "https://a:b@uaa.example.com", want: "https://uaa.example.com", wantWarning: "are ignored"},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			log := &recordingLog{LogService: logger.New()}
			got, err := cleanEndpoint("UAA_ENDPOINT", tt.raw, log)
			if err != nil || got != tt.want {
				t.Errorf("got %q, %v; want %q", got, err, tt.want)
			}
			logged := strings.Join(log.lines, "\n")
			if (tt.wantWarning == "") != (logged == "") || !strings.Contains(logged, tt.wantWarning) {
				t.Errorf("logged %q, want %q", logged, tt.wantWarning)
			}
		})
	}
}

// The driver quotes a DATABASE_URL that it cannot parse, password included.
func TestOpenDatabaseKeepsThePasswordOutOfTheError(t *testing.T) {
	address := func(password string) string {
		return "postgres://scheduler:" + password + "@127.0.0.1:5432/scheduler?sslmode=disable"
	}

	bad := []string{
		"host=127.0.0.1 hunter2", // a setting without a value
		"host=127.0.0.1 port=5432hunter2",
		"host=127.0.0.1 sslmode=disable;hunter2",
		// These parse, with a part of the password as the host.
		address("x@hunter2/y"), address("x@hunter2#y"), address("x@hunter2?y"), address("5/hunter2"),
		address("x@hunter2?k=v"), address("x@hunter2?y;z"), address("x@hunter2?y%zz"), address("x@hunter2/y?k=v"), address("hunter2:?="),
	}
	for _, special := range []string{"/", "#", "?", "%", " ", "[", "^"} {
		bad = append(bad, address("hunter2"+special+"x"))
	}
	for _, dbURL := range bad {
		_, err := openDatabase(dbURL)
		if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "DATABASE_URL") {
			t.Errorf("%s gave %v, want an error that names only the setting", dbURL, err)
		}
	}

	misspelled := strings.Replace(address("hunter2"), "disable", "prefr", 1)
	if _, err := openDatabase(misspelled); err == nil || !strings.Contains(err.Error(), `"sslmode"`) || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a misspelled sslmode gave %v, want an error that names it", err)
	}

	for _, good := range []string{address("hunter2%2Fx"), address("hunter2") + "&application_name=a%40b", "host=127.0.0.1 user=scheduler@example"} {
		db, err := openDatabase(good)
		if err != nil {
			t.Fatalf("%s gave %v", good, err)
		}
		db.Close()
	}
}

func tlsEnv(certFile, keyFile string) func(string) string {
	return func(name string) string {
		return map[string]string{
			"SCHEDULER_TLS_CERT_FILE": certFile,
			"SCHEDULER_TLS_KEY_FILE":  keyFile,
		}[name]
	}
}

// writePair writes the certificate and key of a test server to files, and
// returns a client that trusts the certificate.
func writePair(t *testing.T) (certFile, keyFile string, client *nethttp.Client) {
	t.Helper()
	server := httptest.NewTLSServer(nil)
	t.Cleanup(server.Close)

	key, err := x509.MarshalPKCS8PrivateKey(server.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for file, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: server.Certificate().Raw},
		keyFile:  {Type: "PRIVATE KEY", Bytes: key},
	} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return certFile, keyFile, server.Client()
}

func startServing(t *testing.T, config *tls.Config) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &nethttp.Server{
		ErrorLog: stdlog.New(io.Discard, "", 0), // refused handshakes
		Handler: nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			_, _ = w.Write([]byte("the API"))
		}),
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = serve(server, listener, config) }()
	return listener.Addr().String()
}

func get(t *testing.T, client *nethttp.Client, url string) (int, string) {
	t.Helper()
	response, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

// With a certificate the port answers over TLS only: a plain request must not
// reach the API, or a token could still cross the network unencrypted.
func TestServeWithACertificateRefusesPlainRequests(t *testing.T) {
	certFile, keyFile, client := writePair(t)
	config, err := serverTLS(tlsEnv(certFile, keyFile))
	if err != nil {
		t.Fatal(err)
	}
	address := startServing(t, config)

	if status, body := get(t, client, "https://"+address); status != nethttp.StatusOK || body != "the API" {
		t.Errorf("a TLS request got %d %q", status, body)
	}
	if status, body := get(t, client, "http://"+address); status != nethttp.StatusBadRequest || strings.Contains(body, "the API") {
		t.Errorf("a plain request got %d %q, want 400", status, body)
	}
	// The server's time limits do not cover a stalled HTTP/2 connection.
	conn, err := tls.Dial("tcp", address, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.ConnectionState().NegotiatedProtocol; got != "http/1.1" {
		t.Errorf("the server chose %q, want http/1.1", got)
	}

	if config.MinVersion != tls.VersionTLS12 {
		t.Errorf("the oldest TLS version is %s, want TLS 1.2", tls.VersionName(config.MinVersion))
	}
}

func TestServeWithoutACertificateAnswersPlainRequests(t *testing.T) {
	config, err := serverTLS(tlsEnv("", ""))
	if err != nil || config != nil {
		t.Fatalf("got %v, %v, want no TLS and no error", config, err)
	}
	if status, body := get(t, nethttp.DefaultClient, "http://"+startServing(t, config)); status != nethttp.StatusOK || body != "the API" {
		t.Errorf("a plain request got %d %q", status, body)
	}
}

// Falling back to plain HTTP would hide the mistake, so each of these stops
// the start.
func TestServerTLSRefusesAnIncompletePair(t *testing.T) {
	certFile, keyFile, _ := writePair(t)
	missing := filepath.Join(t.TempDir(), "missing.pem")

	for name, files := range map[string][2]string{
		"certificate only": {certFile, ""},
		"key only":         {"", keyFile},
		"missing file":     {certFile, missing},
		"swapped files":    {keyFile, certFile},
	} {
		t.Run(name, func(t *testing.T) {
			config, err := serverTLS(tlsEnv(files[0], files[1]))
			if err == nil || config != nil {
				t.Fatalf("got %v, %v, want an error", config, err)
			}
			if !strings.Contains(err.Error(), "SCHEDULER_TLS_CERT_FILE") || !strings.Contains(err.Error(), "SCHEDULER_TLS_KEY_FILE") {
				t.Errorf("%q does not name both settings", err)
			}
		})
	}
}

type slowWorkers struct{ work time.Duration }

func (slowWorkers) Submit(func())     {}
func (workers slowWorkers) StopWait() { time.Sleep(workers.work) }

// A CF task can run for hours, so stopping waits for the workers only so long.
func TestStopWorkers(t *testing.T) {
	for _, tt := range []struct {
		work, limit time.Duration
		done        bool
	}{
		{work: 0, limit: 10 * time.Second, done: true},
		{work: 10 * time.Second, limit: 20 * time.Millisecond, done: false},
	} {
		started := time.Now()
		if done := stopWorkers(slowWorkers{tt.work}, tt.limit); done != tt.done {
			t.Errorf("work %s, limit %s: done %t, want %t", tt.work, tt.limit, done, tt.done)
		}
		if took := time.Since(started); took > 5*time.Second {
			t.Errorf("work %s, limit %s: took %s", tt.work, tt.limit, took)
		}
	}
}
