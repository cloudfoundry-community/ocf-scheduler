package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	nethttp "net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	// The embedded zone database is where time.LoadLocation turns when it
	// cannot read a zone from the system zoneinfo, so a read error such as
	// running out of file descriptors cannot make a stored CRON_TZ=
	// schedule look unparseable.
	_ "time/tzdata"

	cfclient "github.com/cloudfoundry/go-cfclient/v3/client"
	cfconfig "github.com/cloudfoundry/go-cfclient/v3/config"
	"github.com/gammazero/workerpool"
	migrate "github.com/rubenv/sql-migrate"

	"github.com/lib/pq"

	"github.com/cloudfoundry-community/ocf-scheduler/broker"
	"github.com/cloudfoundry-community/ocf-scheduler/cf"
	"github.com/cloudfoundry-community/ocf-scheduler/combined"
	"github.com/cloudfoundry-community/ocf-scheduler/core"
	"github.com/cloudfoundry-community/ocf-scheduler/cron"
	"github.com/cloudfoundry-community/ocf-scheduler/http"
	"github.com/cloudfoundry-community/ocf-scheduler/logger"
	"github.com/cloudfoundry-community/ocf-scheduler/postgres"
	"github.com/cloudfoundry-community/ocf-scheduler/postgres/migrations"
)

var AppName = "ocf-scheduler"
var Version = "(development)"

var SemVerMajor string
var SemVerMinor string
var SemVerPatch string
var SemVerPrerelease string
var SemVerBuild string
var BuildDate string
var BuildVcsUrl string
var BuildVcsId string
var BuildVcsIdDate string

var callRunner = http.NewRunService()

func ErrorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// parseMinInterval reads SCHEDULER_MIN_INTERVAL: a Go duration, "" or "0"
// for off. An invalid or negative value is an error and means off.
func parseMinInterval(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("negative duration %s", raw)
	}
	return d, nil
}

// parseSkipSSLValidation reads SCHEDULER_SKIP_SSL_VALIDATION, which is off
// when empty.
func parseSkipSSLValidation(raw string) (bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false, nil
	}
	skip, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("SCHEDULER_SKIP_SSL_VALIDATION must be true or false, got %q", raw)
	}
	return skip, nil
}

// cfConfig configures the CF client, which also asks UAA for the scheduler's
// own token.
func cfConfig(endpoint, clientID, clientSecret string, skipSSLValidation bool) (*cfconfig.Config, error) {
	options := []cfconfig.Option{cfconfig.ClientCredentials(clientID, clientSecret)}
	if skipSSLValidation {
		options = append(options, cfconfig.SkipTLSValidation())
	}
	return cfconfig.New(endpoint, options...)
}

// cleanEndpoint returns the address in the setting called name without a user
// name and password: neither has a use there, and errors quote the address.
func cleanEndpoint(name, raw string, log core.LogService) (string, error) {
	raw = strings.TrimSpace(raw)

	// The UAA client takes an address without a scheme for https.
	scheme := ""
	if !strings.Contains(raw, "://") {
		scheme = "https://"
	}

	endpoint, err := url.Parse(scheme + raw)
	hadUser := err == nil && endpoint.User != nil
	if hadUser {
		endpoint.User = nil
	}
	// An @ that is left belongs to a password that was not percent-encoded.
	if err != nil || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.Host == "" || strings.Contains(endpoint.String(), "@") {
		// Do not quote the address, which can hold a password.
		return "", fmt.Errorf("%s is not a valid http or https URL", name)
	}

	if hadUser {
		log.Warn(AppName, fmt.Sprintf("the user name and password in %s are ignored", name))
	}
	if endpoint.Scheme != "https" {
		log.Warn(AppName, fmt.Sprintf("%s does not use https: someone on the network can read the tokens sent there, and can pose as that server to take the client secret or get in as an admin", name))
	}

	return strings.TrimPrefix(endpoint.String(), scheme), nil
}

// connectCF sets up the CF client and the check of users' tokens from the
// settings that say how to reach the CF API and UAA.
func connectCF(getenv func(string) string, log core.LogService) (*cf.RealCFClient, *cf.AuthService, error) {
	skipSSLValidation, err := parseSkipSSLValidation(getenv("SCHEDULER_SKIP_SSL_VALIDATION"))
	if err != nil {
		return nil, nil, err
	}
	if skipSSLValidation {
		log.Warn(AppName, "SCHEDULER_SKIP_SSL_VALIDATION is true: the certificates of the CF API and UAA are not verified, so someone on the network can read the client secret and users' tokens, and can pose as UAA to get in as an admin")
	}

	cfEndpoint, err := cleanEndpoint("CF_ENDPOINT", getenv("CF_ENDPOINT"), log)
	if err != nil {
		return nil, nil, err
	}
	uaaEndpoint, err := cleanEndpoint("UAA_ENDPOINT", getenv("UAA_ENDPOINT"), log)
	if err != nil {
		return nil, nil, err
	}

	log.Info(AppName, "trying to instantiate a cf client")

	cfg, err := cfConfig(cfEndpoint, getenv("CLIENT_ID"), getenv("CLIENT_SECRET"), skipSSLValidation)
	if err != nil {
		return nil, nil, fmt.Errorf("could not create cf config: %w", err)
	}

	rawClient, err := cfclient.New(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("could not instantiate cf client: %w", err)
	}

	log.Info(AppName, "got the cf client set up")

	cfClient := cf.NewRealCFClient(rawClient)
	return cfClient, cf.NewAuthService(cfClient, log, uaaEndpoint, skipSSLValidation), nil
}

// openDatabase prepares connections to the database in DATABASE_URL.
func openDatabase(dbURL string) (*sql.DB, error) {
	connector, err := pq.NewConnector(dbURL)
	if err != nil {
		// Name the setting only: the error quotes its value, and a missing
		// separator can put the password there.
		if rest, found := strings.CutPrefix(err.Error(), "pq: wrong value for "); found {
			setting, _, _ := strings.Cut(rest, ":")
			return nil, fmt.Errorf("DATABASE_URL is not valid: wrong value for %s", setting)
		}
	}
	if err != nil || splitsPassword(dbURL) {
		// Do not quote the URL, which holds the password.
		return nil, errors.New("DATABASE_URL is not valid. Special characters in its user name, password, database name, and settings must be percent-encoded, such as %2F for a slash or %40 for an @")
	}
	return sql.OpenDB(connector), nil
}

// splitsPassword reports whether dbURL is a URL with an @ after its host. The
// password then holds a /, #, or ? that is not percent-encoded. Such a URL can
// parse, but with a part of the password as the host, which connection errors
// quote.
func splitsPassword(dbURL string) bool {
	if !strings.HasPrefix(dbURL, "postgres") {
		return false
	}
	_, rest, _ := strings.Cut(dbURL, "://")
	end := strings.IndexAny(rest, "/?#")
	return end >= 0 && strings.Contains(rest[end:], "@")
}

func main() {
	log := logger.New()
	tag := AppName
	bm := createBuildMeta(SemVerBuild)
	sv := createSemVer(SemVerMajor, SemVerMinor, SemVerPatch, SemVerPrerelease, bm)
	log.Info(tag, fmt.Sprintf("Version %s Build Date %s", sv, BuildDate))
	log.Info(tag, fmt.Sprintf("Vcs Info Url %s ID %s Date %s", BuildVcsUrl, BuildVcsId, BuildVcsIdDate))

	port := 8000
	portEnv := os.Getenv("SCHEDULER_PORT")
	if len(portEnv) > 0 {
		if t, err := strconv.Atoi(portEnv); err == nil {
			port = t
		}
	}

	for _, name := range []string{"CLIENT_ID", "CLIENT_SECRET"} {
		if len(os.Getenv(name)) == 0 {
			log.Fatal(tag, name+" not set")
		}
	}

	dbURL := os.Getenv("DATABASE_URL")
	if len(dbURL) == 0 {
		log.Fatal(tag, "DATABASE_URL not set")
	}

	for _, name := range []string{"CF_ENDPOINT", "UAA_ENDPOINT"} {
		if len(os.Getenv(name)) == 0 {
			log.Fatal(tag, name+" not set")
		}
	}

	brokerConfig, err := broker.ConfigFromEnv(os.Getenv)
	if err != nil {
		log.Fatal(tag, fmt.Sprintf("invalid service broker configuration: %s", err.Error()))
	}

	tlsConfig, err := serverTLS(os.Getenv)
	if err != nil {
		log.Fatal(tag, err.Error())
	}
	if tlsConfig == nil {
		log.Warn(tag, "SCHEDULER_TLS_CERT_FILE is not set: the API is served over plain HTTP, so someone on the network between the router and the scheduler can read users' tokens and the broker password")
	}

	// Set up the CF client before migrating the database: a certificate that
	// cannot be verified then leaves the database as the last release had it.
	cfClient, auth, err := connectCF(os.Getenv, log)
	if err != nil {
		log.Fatal(tag, err.Error())
	}

	db, err := openDatabase(dbURL)
	if err != nil {
		log.Fatal(tag, err.Error())
	}
	defer db.Close()

	log.Debug(tag, fmt.Sprintf("migration collection size %d", len(migrations.Collection.Migrations)))

	// Start against a database that a newer release has migrated, so that
	// rolling back to this release works. Releases before 2.2.0 lack this and
	// refuse such a database.
	migrate.SetIgnoreUnknown(true)

	n, err := migrate.Exec(db, "postgres", migrations.Collection, migrate.Up)
	if err != nil {
		log.Fatal(tag, fmt.Sprintf("could not update database schema: %s", err.Error()))
	}

	log.Info(tag, func(n int) string {
		phrase, plural := "database migration", "s"
		var count string

		if n == 0 {
			count = "no"
		} else {
			count = strconv.Itoa(n)
			if n == 1 {
				plural = ""
			}
		}
		return fmt.Sprintf("Applied %s %s%s", count, phrase, plural)
	}(n))

	log.Info(tag, "trying to acquire the desired number of workers")

	workerNum := 20
	workerNumStr, exists := os.LookupEnv("SCHEDULER_WORKERS")
	if !exists {
		log.Info(tag, "No SCHEDULER_WORKERS provided, defaulting to 20")
	} else {
		workerNum, err = strconv.Atoi(workerNumStr)
		if err != nil || workerNum < 10 {
			log.Warn(tag, fmt.Sprintf("Invalid SCHEDULER_WORKERS value '%s': %v, defaulting to 20", workerNumStr, ErrorString(err)))
			workerNum = 20
		}
	}
	log.Info(tag, fmt.Sprintf("SCHEDULER_WORKERS set to %d", workerNum))

	minInterval, err := parseMinInterval(os.Getenv("SCHEDULER_MIN_INTERVAL"))
	if err != nil {
		log.Warn(tag, fmt.Sprintf("Invalid SCHEDULER_MIN_INTERVAL: %v, defaulting to 0 (off)", err))
	}
	log.Info(tag, fmt.Sprintf("SCHEDULER_MIN_INTERVAL set to %s", minInterval))

	timezonePath := filepath.Join(core.TimezoneJsonDir, core.TimezoneJsonBase)
	if err := cron.InitializeTimezones(timezonePath); err != nil {
		log.Warn(tag, fmt.Sprintf("Cannot process timezone file: %v", err.Error()))
		log.Warn(tag, "Starting scheduler without timezones loaded")
	} else {
		if serverTimezone, err := cron.GetServerTimezone(); err == nil {
			log.Info(tag, fmt.Sprintf("Sever timezone is %s", serverTimezone))
		}
		log.Info(tag, fmt.Sprintf("Timezone file loaded successfully with %d entries", len(cron.TimezonesSlice)))
	}

	jobs := postgres.NewJobService(db)
	calls := postgres.NewCallService(db)
	info := cf.NewInfoService(cfClient)
	jobRunner := cf.NewRunService(cfClient)
	schedules := postgres.NewScheduleService(db)
	executions := postgres.NewExecutionService(db)
	runner := combined.NewRunService(
		map[string]core.RunService{
			"job":  jobRunner,
			"call": callRunner,
		},
	)

	workers := workerpool.New(workerNum)
	defer func() {
		if !stopWorkers(workers, workersStopLimit) {
			log.Warn(tag, "stopping with runs that are not finished: the next start settles them")
		}
	}()

	cronService := cron.NewCronService(log, cron.Rules{MinInterval: minInterval})
	cronService.Start()
	defer func() {
		ctx := cronService.Stop()
		<-ctx.Done()
	}()

	services := &core.Services{
		Jobs:       jobs,
		Calls:      calls,
		Info:       info,
		Schedules:  schedules,
		Workers:    workers,
		Runner:     runner,
		Executions: executions,
		Cron:       cronService,
		Logger:     log,
		Auth:       auth,
	}

	var brokerHandler nethttp.Handler
	if brokerConfig.Enabled {
		if !strings.HasPrefix(strings.ToLower(brokerConfig.APIURL), "https:") {
			log.Warn(tag, broker.EnvAPIURL+" does not use https: apps that use it send their tokens without encryption")
		}

		services.Instances = postgres.NewInstanceService(db)
		services.Bindings = postgres.NewBindingService(db)
		services.RequireBinding = brokerConfig.RequireBinding

		brokerHandler, err = broker.NewHandler(services, brokerConfig)
		if err != nil {
			log.Fatal(tag, fmt.Sprintf("could not start the service broker: %s", err.Error()))
		}

		log.Info(tag, fmt.Sprintf(
			"serving the service broker under /v2 for user %s with api_url %s and require_binding %t",
			brokerConfig.Username,
			brokerConfig.APIURL,
			brokerConfig.RequireBinding,
		))
	} else {
		log.Info(tag, "the service broker is off")
	}

	// Settle what the last scheduler left, before schedules and the API add runs
	pending, err := executions.Pending()
	if err != nil {
		log.Error(tag, fmt.Sprintf("could not look for unfinished runs: %s", err.Error()))
	}
	log.Info(tag, fmt.Sprintf("found %d unfinished runs", len(pending)))
	jobRunner.Settle(services, pending)

	// Load up all existing schedules
	log.Info(tag, "loading existing schedules")
	for _, schedule := range schedules.Enabled() {
		if schedule.RefType == "job" {
			if job, err := jobs.Get(schedule.RefGUID); err == nil {
				log.Info(
					tag,
					fmt.Sprintf(
						"loading job schedule for %s (%s)",
						job.Name,
						schedule.Expression,
					),
				)

				if err := cronService.Add(core.NewJobRun(job, schedule, services)); err != nil {
					log.Error(tag, fmt.Sprintf("not loading schedule %s for job %s: %v", schedule.GUID, job.Name, err))
				}
			} else {
				log.Warn(tag, fmt.Sprintf("skipping schedule %s: job %s not found", schedule.GUID, schedule.RefGUID))
			}
		} else {
			if call, err := calls.Get(schedule.RefGUID); err == nil {
				log.Info(
					tag,
					fmt.Sprintf(
						"loading call schedule for %s (%s)",
						call.Name,
						schedule.Expression,
					),
				)

				if err := cronService.Add(core.NewCallRun(call, schedule, services)); err != nil {
					log.Error(tag, fmt.Sprintf("not loading schedule %s for call %s: %v", schedule.GUID, call.Name, err))
				}
			} else {
				log.Warn(tag, fmt.Sprintf("skipping schedule %s: call %s not found", schedule.GUID, schedule.RefGUID))
			}
		}
	}

	// Schedule cleanup tasks
	retentionPeriod := 5 * 30 * 24 * time.Hour // 30 days
	ticker := time.NewTicker(24 * time.Hour)   // run cleanup every day
	quit := make(chan struct{})
	signalChan := make(chan os.Signal, 1) // New channel for OS signals

	go func() {
		for {
			select {
			case <-ticker.C:
				log.Info(tag, "Starting cleanup of old executions")

				deletedExecutions, err := executions.CleanupOldExecutions(retentionPeriod)
				if err != nil {
					log.Error(tag, fmt.Sprintf("Error cleaning up old executions: %s", err.Error()))
				} else {
					if len(deletedExecutions) == 0 {
						log.Info(tag, "No executions were deleted.")
					} else {
						for _, execution := range deletedExecutions {
							log.Info(tag, fmt.Sprintf("Deleted execution: %s, Last Updated: %s", execution["guid"], execution["execution_end_time"]))
						}
					}
				}

			case <-quit:
				ticker.Stop()
				return
			}
		}
	}()

	server := http.Server(fmt.Sprintf("0.0.0.0:%d", port), services, brokerHandler)

	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		log.Fatal(tag, fmt.Sprintf("could not listen for connections: %s", err.Error()))
	}

	go func() {
		if err := serve(server, listener, tlsConfig); err != nil {
			log.Info(tag, "stopping the server")
		}
	}()

	log.Info(tag, fmt.Sprintf("listening for connections on %s", server.Addr))

	signal.Notify(signalChan, os.Interrupt, syscall.SIGTERM) // BOSH stops the scheduler with SIGTERM

	<-signalChan // Wait for signal

	// Stop the cleanup ticker
	close(quit)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		log.Error(tag, fmt.Sprintf("server shutdown failed: %s", err.Error()))
	}
}

// workersStopLimit is how long a stopping scheduler waits for its runs. With
// the 5 seconds for the API, it stays within the 30 that monit gives it.
const workersStopLimit = 20 * time.Second

// stopWorkers waits up to limit for the workers to finish, and reports whether
// they did.
func stopWorkers(workers core.WorkerService, limit time.Duration) bool {
	done := make(chan struct{})
	go func() {
		workers.StopWait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(limit):
		return false
	}
}

// serverTLS reads the certificate and key to serve with. It returns nil when
// neither is set: the scheduler then serves plain HTTP.
func serverTLS(getenv func(string) string) (*tls.Config, error) {
	certFile, keyFile := getenv("SCHEDULER_TLS_CERT_FILE"), getenv("SCHEDULER_TLS_KEY_FILE")
	if certFile == "" && keyFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, errors.New("SCHEDULER_TLS_CERT_FILE and SCHEDULER_TLS_KEY_FILE must be set together")
	}

	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("SCHEDULER_TLS_CERT_FILE and SCHEDULER_TLS_KEY_FILE do not hold a certificate and its key: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, nil
}

// serve answers requests on listener, over TLS when tlsConfig is not nil.
func serve(server *nethttp.Server, listener net.Listener, tlsConfig *tls.Config) error {
	if tlsConfig != nil {
		server.TLSConfig = tlsConfig
		// The read header timeout does not end a stalled HTTP/2 connection.
		server.Protocols = new(nethttp.Protocols)
		server.Protocols.SetHTTP1(true)
		return server.ServeTLS(listener, "", "")
	}
	return server.Serve(listener)
}
