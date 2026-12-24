package http

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
)

// startAttempts and startBackoff bound how often Execute tries to mark an
// execution started. The wait starts at startBackoff and doubles after each
// failure.
var (
	startAttempts = 5
	startBackoff  = time.Second
)

// callClient sends the scheduled calls. A call carries its Authorization
// header, so the client never goes from https to http, which would send the
// header without encryption.
var callClient = &http.Client{
	Timeout: 20 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		// The client names the previous address here, and its query can hold
		// a token.
		req.Header.Del("Referer")
		if from := via[len(via)-1].URL; from.Scheme == "https" && req.URL.Scheme != "https" {
			// The router ends TLS and hands an app plain http, so an app can
			// name its own address with http. The router serves it over https.
			port := req.URL.Port()
			if !strings.EqualFold(req.URL.Hostname(), from.Hostname()) || (port != "" && port != "80") {
				return errors.New("refused a redirect from https to http")
			}
			req.URL.Scheme = "https"
			req.URL.Host = strings.TrimSuffix(req.URL.Host, ":80")
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	},
}

type RunService struct {
}

func NewRunService() *RunService {
	return &RunService{}
}

func (service *RunService) Execute(services *core.Services, execution *core.Execution, executable core.Executable) {
	services.Workers.Submit(func() {
		defer core.RecoverRun(services, execution, "http-run-service")

		tag := "http-run-service"

		// A run that cannot mark its execution started is skipped, rather
		// than send a request whose outcome the execution may never record.
		if !core.StartRun(services, execution, tag, startAttempts, startBackoff) {
			return
		}

		call, err := executable.ToCall()
		if err != nil {
			message := fmt.Sprintf(
				"cannot handle executables of type %s",
				executable.Type(),
			)

			services.Logger.Error(tag, message)
			services.Executions.UpdateMessage(execution, message)
			services.Executions.Fail(execution)
			return
		}

		// do real stuff
		startmsg := fmt.Sprintf("Starting call %s (%s)", call.Name, call.GUID)
		services.Logger.Info(tag, startmsg)

		target, err := url.Parse(call.URL)
		if err == nil && target.Scheme != "https" {
			services.Logger.Warn(tag, fmt.Sprintf("call %s (%s) does not use https: its Authorization header is sent without encryption", call.Name, call.GUID))
		}
		if err != nil {
			// The error quotes the URL, which can hold a password.
			services.Logger.Warn(tag, fmt.Sprintf("malformed URL for call %s (%s)", call.Name, call.GUID))
			services.Executions.UpdateMessage(execution, "failed due to malformed URL")
			services.Executions.Fail(execution)
		} else if err := post(target, call.AuthHeader); err != nil {
			services.Executions.UpdateMessage(execution, err.Error())
			services.Executions.Fail(execution)
		} else {
			services.Executions.UpdateMessage(execution, "POST success")
			services.Executions.Success(execution)
		}

		finishmsg := fmt.Sprintf("Finishing call %s (%s)", call.Name, call.GUID)
		services.Logger.Info(tag, finishmsg)
	})
}

// post sends an empty POST to target, without the user name and password it can
// hold, and reports any response other than a 2xx as an error.
func post(target *url.URL, authHeader string) error {
	address := url.URL{Scheme: target.Scheme, Host: target.Host, Path: target.Path, RawPath: target.RawPath, RawQuery: target.RawQuery}

	request, err := http.NewRequest(http.MethodPost, address.String(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", authHeader)

	response, err := callClient.Do(request)
	if err != nil {
		// The address of a redirect can hold a password or a signature, and
		// the call's own query can hold a token.
		var failed *url.Error
		if errors.As(err, &failed) {
			if failed.URL != address.String() {
				return fmt.Errorf("after a redirect: %w", failed.Err)
			}
			address.RawQuery = ""
			failed.URL = address.String()
		}
		if strings.Contains(err.Error(), "failed to parse Location header") {
			return errors.New("redirected to a malformed address")
		}
		return err
	}
	defer response.Body.Close()

	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("response status: %d", response.StatusCode)
	}
	return nil
}
