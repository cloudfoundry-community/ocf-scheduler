package http

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
	"github.com/cloudfoundry-community/ocf-scheduler/logger"
	"github.com/cloudfoundry-community/ocf-scheduler/mock"
)

// inlineWorkers runs each submitted function before Submit returns.
type inlineWorkers struct{}

func (inlineWorkers) Submit(work func()) { work() }
func (inlineWorkers) StopWait()          {}

// panickingExecutable panics when the runner asks for its call, standing in
// for any bug that panics inside a worker.
type panickingExecutable struct{}

func (panickingExecutable) Type() string                { return "call" }
func (panickingExecutable) ToJob() (*core.Job, error)   { return nil, nil }
func (panickingExecutable) ToCall() (*core.Call, error) { panic("call lookup blew up") }

// The worker pool does not recover panics, so a panic in a run would end the
// scheduler. The run recovers it and fails the execution instead.
func TestRunService_ExecuteRecoversAPanic(t *testing.T) {
	services := &core.Services{
		Workers:    inlineWorkers{},
		Executions: mock.NewExecutionService(),
		Logger:     logger.New(),
	}

	execution, err := services.Executions.Persist(&core.Execution{})
	if err != nil {
		t.Fatal(err)
	}

	NewRunService().Execute(services, execution, panickingExecutable{})

	if execution.State != "FAILED" {
		t.Errorf("execution state is %q, want FAILED", execution.State)
	}
	if !strings.Contains(execution.Message, "call lookup blew up") {
		t.Errorf("execution message is %q, want it to name the panic", execution.Message)
	}
}

// stallingExecutions fails the first startFailures calls to Start.
type stallingExecutions struct {
	*mock.ExecutionService
	startFailures, starts int
}

func (executions *stallingExecutions) Start(execution *core.Execution) (*core.Execution, error) {
	executions.starts++
	if executions.starts <= executions.startFailures {
		return nil, errors.New("database unavailable")
	}
	return executions.ExecutionService.Start(execution)
}

// A brief database error while marking the execution started costs only a
// retry. A run that never gets marked started sends no request, because the
// execution might never record how the call went, and its execution is
// failed rather than left PENDING.
func TestRunService_ExecuteRetriesStartingTheExecution(t *testing.T) {
	savedAttempts, savedBackoff := startAttempts, startBackoff
	startAttempts, startBackoff = 3, time.Millisecond
	defer func() { startAttempts, startBackoff = savedAttempts, savedBackoff }()

	tests := []struct {
		name          string
		startFailures int
		wantRequests  int32
		wantState     string
	}{
		{name: "a passing failure", startFailures: 1, wantRequests: 1, wantState: "SUCCEEDED"},
		{name: "a failure that outlasts every attempt", startFailures: 100, wantRequests: 0, wantState: "FAILED"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
			}))
			defer server.Close()

			executions := &stallingExecutions{ExecutionService: mock.NewExecutionService(), startFailures: tt.startFailures}
			services := &core.Services{Workers: inlineWorkers{}, Executions: executions, Logger: logger.New()}
			execution, err := executions.Persist(&core.Execution{})
			if err != nil {
				t.Fatal(err)
			}

			NewRunService().Execute(services, execution, &core.Call{GUID: "call-guid", Name: "ping", URL: server.URL})

			if n := requests.Load(); n != tt.wantRequests {
				t.Errorf("sent %d requests, want %d", n, tt.wantRequests)
			}
			if execution.State != tt.wantState {
				t.Errorf("execution state is %q, want %q", execution.State, tt.wantState)
			}
		})
	}
}

// A call carries its Authorization header, so it goes only to a server whose
// certificate verifies.
func TestRunService_ExecuteVerifiesTheCertificate(t *testing.T) {
	reached := false
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	server.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes
	server.StartTLS()
	defer server.Close()

	services := &core.Services{
		Workers:    inlineWorkers{},
		Executions: mock.NewExecutionService(),
		Logger:     logger.New(),
	}
	execution, err := services.Executions.Persist(&core.Execution{})
	if err != nil {
		t.Fatal(err)
	}

	NewRunService().Execute(services, execution, &core.Call{GUID: "call-guid", URL: server.URL})

	if reached || execution.State != "FAILED" || !strings.Contains(execution.Message, "certificate") {
		t.Errorf("reached %v, state %q, message %q; want a failed run that names the certificate", reached, execution.State, execution.Message)
	}
}

// A call carries its Authorization header, so it never follows a redirect
// that would send the header without encryption.
func TestRunService_ExecuteRefusesARedirectToHTTP(t *testing.T) {
	var headers []string
	var referer string
	plain := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Get("Authorization"))
	}))
	defer plain.Close()

	secure := httptest.NewUnstartedServer(nil)
	secure.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/down":
			target, _ := url.Parse(plain.URL)
			target.User = url.UserPassword("admin", "hunter2")
			http.Redirect(w, r, target.String(), http.StatusTemporaryRedirect)
		case "/moved":
			http.Redirect(w, r, "/new", http.StatusTemporaryRedirect)
		case "/loop":
			target, _ := url.Parse("https://" + r.Host + "/loop")
			target.User = url.UserPassword("admin", "hunter2")
			http.Redirect(w, r, target.String(), http.StatusTemporaryRedirect)
		case "/gone":
			http.Redirect(w, r, "https://127.0.0.1:1/cb?signature=hunter2", http.StatusTemporaryRedirect)
		case "/malformed":
			w.Header().Set("Location", "https://admin:hunter2@bad host/")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/new":
			headers = append(headers, r.Header.Get("Authorization"))
			referer = r.Header.Get("Referer")
		}
	})
	secure.StartTLS()
	defer secure.Close()

	saved := http.DefaultTransport
	http.DefaultTransport = secure.Client().Transport // trusts the test server
	defer func() { http.DefaultTransport = saved }()

	tests := []struct {
		url, wantState, wantMessage string
		wantHeaders                 int
	}{
		{url: secure.URL + "/down", wantState: "FAILED", wantMessage: "redirect from https to http"},
		{url: secure.URL + "/moved?token=hunter2", wantState: "SUCCEEDED", wantMessage: "POST success", wantHeaders: 1},
		{url: secure.URL + "/loop", wantState: "FAILED", wantMessage: "stopped after 10 redirects"},
		{url: secure.URL + "/gone", wantState: "FAILED", wantMessage: "after a redirect: dial tcp"},
		{url: secure.URL + "/malformed", wantState: "FAILED", wantMessage: "malformed address"},
		{url: plain.URL, wantState: "SUCCEEDED", wantMessage: "POST success", wantHeaders: 1},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			headers, referer = nil, ""
			services := &core.Services{Workers: inlineWorkers{}, Executions: mock.NewExecutionService(), Logger: logger.New()}
			execution, err := services.Executions.Persist(&core.Execution{})
			if err != nil {
				t.Fatal(err)
			}

			NewRunService().Execute(services, execution, &core.Call{GUID: "call-guid", URL: tt.url, AuthHeader: "bearer x"})

			if execution.State != tt.wantState || !strings.Contains(execution.Message, tt.wantMessage) {
				t.Errorf("state %q, message %q; want %s and %q", execution.State, execution.Message, tt.wantState, tt.wantMessage)
			}
			if strings.Contains(execution.Message, "hunter2") {
				t.Errorf("message %q holds the password of the redirect", execution.Message)
			}
			if referer != "" {
				t.Errorf("the redirect's target was told the call's address, %q", referer)
			}
			if len(headers) != tt.wantHeaders || (len(headers) == 1 && headers[0] != "bearer x") {
				t.Errorf("the header arrived as %q, want it %d time(s)", headers, tt.wantHeaders)
			}
		})
	}
}

// The router ends TLS and hands an app plain http, so an app that builds a full
// address from what it receives redirects to http on its own host. The call
// follows that over https, and its Authorization header stays encrypted.
func TestRunService_ExecuteFollowsAnAppsOwnRedirectOverHTTPS(t *testing.T) {
	var arrived []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if location := r.URL.Query().Get("to"); location != "" {
			http.Redirect(w, r, location, http.StatusPermanentRedirect)
			return
		}
		if r.URL.Path == "/insists" {
			http.Redirect(w, r, "http://example.com/insists", http.StatusPermanentRedirect)
			return
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		arrived = append(arrived, r.Method+" "+scheme+"://"+r.Host+r.URL.Path+" "+r.Header.Get("Authorization"))
	})
	plain, secure := httptest.NewServer(handler), httptest.NewTLSServer(handler)
	defer plain.Close()
	defer secure.Close()

	// The test servers stand in for the standard ports of every host.
	transport := secure.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		target := plain.Listener.Addr().String()
		if strings.HasSuffix(address, ":443") {
			target = secure.Listener.Addr().String()
		}
		return new(net.Dialer).DialContext(ctx, network, target)
	}
	saved := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = saved }()

	const refused = "refused a redirect from https to http"
	tests := []struct{ name, path, wantMessage, wantArrived string }{
		{"own host", "/?to=http://example.com/done", "POST success", "POST https://example.com/done bearer x"},
		{"own host with the standard port", "/?to=http://example.com:80/done", "POST success", "POST https://example.com/done bearer x"},
		{"own host in capitals", "/?to=http://EXAMPLE.com/done", "POST success", "POST https://EXAMPLE.com/done bearer x"},
		{"own host with another port", "/?to=http://example.com:8080/done", refused, ""},
		{"another host", "/?to=http://www.example.com/done", refused, ""},
		{"an app that insists on http", "/insists", "stopped after 10 redirects", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			arrived = nil
			services := &core.Services{Workers: inlineWorkers{}, Executions: mock.NewExecutionService(), Logger: logger.New()}
			execution, err := services.Executions.Persist(&core.Execution{})
			if err != nil {
				t.Fatal(err)
			}

			NewRunService().Execute(services, execution, &core.Call{GUID: "call-guid", URL: "https://example.com" + tt.path, AuthHeader: "bearer x"})

			if !strings.Contains(execution.Message, tt.wantMessage) {
				t.Errorf("state %q, message %q; want %q", execution.State, execution.Message, tt.wantMessage)
			}
			if got := strings.Join(arrived, ", "); got != tt.wantArrived {
				t.Errorf("arrived %q, want %q", got, tt.wantArrived)
			}
		})
	}
}

// recordingLog keeps the warnings.
type recordingLog struct {
	core.LogService
	lines []string
}

func (l *recordingLog) Warn(_, message string) { l.lines = append(l.lines, message) }

// A call sends a POST without a body, to the path and the query as written. The
// query can hold a token, so no message repeats it.
func TestRunService_ExecuteSendsTheRequest(t *testing.T) {
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.String() + " " + r.Header.Get("Authorization") + " " + string(body)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer server.Close()

	warnings := &recordingLog{LogService: logger.New()}
	services := &core.Services{Workers: inlineWorkers{}, Executions: mock.NewExecutionService(), Logger: warnings}
	for url, wantMessage := range map[string]string{
		server.URL + "/a%2Fb%20c?job=5&at=%2Fx+y":            "response status: 418",
		"http://admin:hunter2@bad host":                      "failed due to malformed URL",
		"http://admin:hunter2@127.0.0.1:0/run?token=hunter2": "connect",
	} {
		execution, err := services.Executions.Persist(&core.Execution{})
		if err != nil {
			t.Fatal(err)
		}
		NewRunService().Execute(services, execution, &core.Call{GUID: "call-guid", URL: url, AuthHeader: "bearer x"})
		if execution.State != "FAILED" || !strings.Contains(execution.Message, wantMessage) || strings.Contains(execution.Message, "hunter2") {
			t.Errorf("%s: state %q, message %q; want FAILED and %q", url, execution.State, execution.Message, wantMessage)
		}
	}
	if want := "POST /a%2Fb%20c?job=5&at=%2Fx+y bearer x "; got != want {
		t.Errorf("sent %q, want %q", got, want)
	}
	logged := strings.Join(warnings.lines, "\n")
	if strings.Contains(logged, "hunter2") || !strings.Contains(logged, "malformed URL") {
		t.Errorf("logged %q, want a warning about the URL without its password", logged)
	}
	if n := strings.Count(logged, "does not use https"); n != 2 {
		t.Errorf("logged %q, want a warning for each of the 2 calls sent without https, got %d", logged, n)
	}
}
