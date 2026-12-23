package main

import (
	"context"
	"database/sql"
	"fmt"
	nethttp "net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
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

	_ "github.com/lib/pq"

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

	clientID := os.Getenv("CLIENT_ID")
	if len(clientID) == 0 {
		log.Fatal(tag, "CLIENT_ID not set")
	}

	clientSecret := os.Getenv("CLIENT_SECRET")
	if len(clientSecret) == 0 {
		log.Fatal(tag, "CLIENT_SECRET not set")
	}

	dbURL := os.Getenv("DATABASE_URL")
	if len(dbURL) == 0 {
		log.Fatal(tag, "DATABASE_URL not set")
	}

	cfEndpoint := os.Getenv("CF_ENDPOINT")
	if len(cfEndpoint) == 0 {
		log.Fatal(tag, "CF_ENDPOINT not set")
	}

	uaaEndpoint := os.Getenv("UAA_ENDPOINT")
	if len(uaaEndpoint) == 0 {
		log.Fatal(tag, "UAA_ENDPOINT not set")
	}

	skipSSLValidation, err := parseSkipSSLValidation(os.Getenv("SCHEDULER_SKIP_SSL_VALIDATION"))
	if err != nil {
		log.Fatal(tag, err.Error())
	}
	if skipSSLValidation {
		log.Warn(tag, "SCHEDULER_SKIP_SSL_VALIDATION is true: the certificates of the CF API and UAA are not verified")
	}

	brokerConfig, err := broker.ConfigFromEnv(os.Getenv)
	if err != nil {
		log.Fatal(tag, fmt.Sprintf("invalid service broker configuration: %s", err.Error()))
	}

	// Set up the CF client before migrating the database: a certificate that
	// cannot be verified then leaves the database as the last release had it.
	log.Info(tag, "trying to instantiate a cf client")

	cfg, err := cfConfig(cfEndpoint, clientID, clientSecret, skipSSLValidation)
	if err != nil {
		log.Fatal(tag, fmt.Sprintf("could not create cf config: %s", err.Error()))
	}

	rawClient, err := cfclient.New(cfg)
	if err != nil {
		log.Fatal(tag, fmt.Sprintf("could not instantiate cf client: %s", err.Error()))
	}

	cfClient := cf.NewRealCFClient(rawClient)

	log.Info(tag, "got the cf client set up")

	db, err := sql.Open("postgres", dbURL)
	if err != nil {
		panic(fmt.Sprintf("could not open the database: %s", err.Error()))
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

	auth := cf.NewAuthService(cfClient, log, skipSSLValidation)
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
	defer workers.StopWait()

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

	go func() {
		if err := server.ListenAndServe(); err != nil {
			log.Info(tag, "stopping the server")
		}
	}()

	log.Info(tag, fmt.Sprintf("listening for connections on %s", server.Addr))

	signal.Notify(signalChan, os.Interrupt) // Use signalChan for signal notification

	<-signalChan // Wait for signal

	// Stop the cleanup ticker
	close(quit)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		log.Fatal(tag, fmt.Sprintf("server shutdown failed: %s", err.Error()))
	}
}
