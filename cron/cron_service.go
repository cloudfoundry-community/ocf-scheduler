package cron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	cron "github.com/netresearch/go-cron"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
)

// type TimezoneSlice []Timezone
var TimezonesSlice core.TimezoneSlice = make(core.TimezoneSlice, 0, 800)

type TimezoneMap map[string]core.Timezone

var TimezonesMap TimezoneMap = make(TimezoneMap, 800)

type TimezoneFileState struct {
	Filename string
	ModTime  time.Time
	FileSize int64
}

var TimezoneFile TimezoneFileState

func (tzs *TimezoneFileState) IsModified() (bool, error) {
	if tzs.Filename == "" {
		return true, nil
	}
	stat, err := os.Stat(tzs.Filename)
	if err != nil {
		return false, err
	}
	return !stat.ModTime().Equal(tzs.ModTime) || tzs.FileSize != stat.Size(), nil
}

func (tzs *TimezoneFileState) SetState() error {
	if tzs.Filename != "" {
		stat, err := os.Stat(tzs.Filename)
		if err != nil {
			return err
		}
		tzs.ModTime = stat.ModTime()
		tzs.FileSize = stat.Size()
		return nil
	}
	return fmt.Errorf("timezone file not set")
}

type CronService struct {
	*cron.Cron
	log     core.LogService
	rules   Rules
	mapping map[string]cron.EntryID
	// due holds the times each job and call has run, so that schedules of one
	// job that are due together run it once.
	due cron.Locker
	// locker guards mapping, which HTTP handlers and the service broker
	// change concurrently.
	locker sync.Mutex
}

func GetServerTimezone() (string, error) {
	for _, tz := range TimezonesSlice {
		if tz.IsServerTimeZone != "" {
			return tz.Name, nil
		}
	}
	return "", errors.New("No server timezone found")
}

func InitializeTimezones(file string) error {

	stat, err := os.Stat(file)
	if err != nil {
		return err
	}

	fileData, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	err = json.Unmarshal(fileData, &TimezonesSlice)
	if err != nil {
		return err
	}

	TimezoneFile.Filename = file
	TimezoneFile.ModTime = stat.ModTime()
	TimezoneFile.FileSize = stat.Size()
	return nil
}

func NewCronService(log core.LogService, rules Rules) *CronService {
	return &CronService{
		Cron:    cron.New(cron.WithParser(cron.FullParser())),
		log:     log,
		rules:   rules,
		mapping: make(map[string]cron.EntryID),
		due:     cron.NewMemoryLocker(nil),
	}
}

// cronLog passes go-cron's messages to the scheduler's log.
type cronLog struct{ core.LogService }

func (log cronLog) Info(message string, details ...any) {
	log.LogService.Info("cron-service", fmt.Sprintf("%s %v", message, details))
}

func (log cronLog) Error(err error, message string, details ...any) {
	log.LogService.Error("cron-service", fmt.Sprintf("%s: %v %v", message, err, details))
}

// Add registers the runnable's schedule. Only a parse failure stops it, and
// that error wraps core.ErrInvalidSchedule: a stored schedule that breaks a
// later policy rule (never fires, under the minimum interval) still loads,
// with a warning, so raising a limit never silently stops existing
// schedules. Create rejects those before Add.
func (service *CronService) Add(runnable core.Runnable) error {
	schedule := runnable.Schedule()
	analysis := Analyze(schedule.Expression, schedule.RefGUID, 0, 0, service.rules, time.Now())
	if analysis.Schedule == nil {
		var mistakes []string
		for _, finding := range analysis.Result.Errors {
			mistakes = append(mistakes, finding.Message)
		}
		return fmt.Errorf("%w %q: %s", core.ErrInvalidSchedule, schedule.Expression, strings.Join(mistakes, "; "))
	}
	for _, finding := range analysis.Result.Errors {
		service.log.Warn("cron-service", fmt.Sprintf("schedule %s (%s): %s", schedule.GUID, schedule.Expression, finding.Message))
	}

	process := func(ctx context.Context) {
		tag := "cron-service"

		if runnable.Job() != nil {
			job := runnable.Job()

			message := fmt.Sprintf(
				"running job %s (%s) [%s]",
				job.Name,
				job.Command,
				schedule.Expression,
			)

			service.log.Info(tag, message)
		} else {
			call := runnable.Call()

			message := fmt.Sprintf(
				"performing call %s (%s) [%s]",
				call.Name,
				call.URL,
				schedule.Expression,
			)

			service.log.Info(tag, message)
		}

		run, _ := cron.RunInfoFromContext(ctx)
		runnable.Run(run.ScheduledTime)
	}

	service.locker.Lock()
	defer service.locker.Unlock()

	// A schedule has at most one entry. Adding it again, as resuming an app
	// can, replaces the entry rather than firing the schedule twice.
	if existing, found := service.mapping[schedule.GUID]; found {
		service.Remove(existing)
		delete(service.mapping, schedule.GUID)
	}

	once := cron.SkipDuplicateRuns(service.due, schedule.RefType+":"+schedule.RefGUID, 5*time.Minute, cronLog{service.log})
	id, err := service.ScheduleJob(analysis.Schedule, once(cron.FuncJobWithContext(process)))
	if err != nil {
		return err
	}

	service.mapping[schedule.GUID] = id
	service.logMappingSize("Added job to cron service")

	return nil
}

func (service *CronService) Delete(runnable core.Runnable) error {
	service.locker.Lock()
	defer service.locker.Unlock()

	id, found := service.mapping[runnable.Schedule().GUID]
	if !found {
		return core.ErrNotScheduled
	}

	service.Remove(id)
	delete(service.mapping, runnable.Schedule().GUID)
	service.logMappingSize("Deleted job from cron service")

	return nil
}

func (service *CronService) Count() int {
	return len(service.Entries())
}

// Analyze applies this service's rules to expression, keyed by key (the job
// or call GUID; empty for a bare expression). Runs are listed from from;
// the zero time means now.
func (service *CronService) Analyze(expression, key string, next, prev int, from time.Time) core.ScheduleAnalysis {
	if from.IsZero() {
		from = time.Now()
	}
	from = from.In(time.Local) // a schedule without CRON_TZ runs in the server's zone
	result := Analyze(expression, key, next, prev, service.rules, from).Result
	if result.Location == "Local" {
		if name, err := GetServerTimezone(); err == nil {
			result.Location = name
		}
	}
	return result
}

func (service *CronService) MappingSize() int {
	service.locker.Lock()
	defer service.locker.Unlock()

	return len(service.mapping)
}

// Scheduled reports whether a schedule GUID has a cron entry.
func (service *CronService) Scheduled(scheduleGUID string) bool {
	service.locker.Lock()
	defer service.locker.Unlock()

	_, found := service.mapping[scheduleGUID]
	return found
}

// logMappingSize must be called with locker held.
func (service *CronService) logMappingSize(action string) {
	service.log.Info("cron-service", fmt.Sprintf("%s: current mapping size is %d", action, len(service.mapping)))
}

func (service *CronService) GetTimezones() (*core.TimezoneSlice, error) {
	return &TimezonesSlice, nil
}
