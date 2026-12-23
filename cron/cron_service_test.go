package cron

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cron "github.com/netresearch/go-cron"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
	"github.com/cloudfoundry-community/ocf-scheduler/logger"
)

type stubRun struct{ schedule *core.Schedule }

func (r stubRun) Run(time.Time)            {}
func (r stubRun) Services() *core.Services { return nil }
func (r stubRun) Job() *core.Job           { return &core.Job{Name: "stub"} }
func (r stubRun) Call() *core.Call         { return nil }
func (r stubRun) Schedule() *core.Schedule { return r.schedule }

// recordingRun keeps the times its runs were due.
type recordingRun struct {
	stubRun
	mu  sync.Mutex
	due []time.Time
}

func (r *recordingRun) Run(scheduled time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.due = append(r.due, scheduled)
}

// onFakeClock moves the service to a clock that the test advances.
func onFakeClock(service *CronService, from time.Time) *cron.FakeClock {
	clock := cron.NewFakeClock(from)
	service.Cron = cron.New(cron.WithClock(clock), cron.WithParser(cron.FullParser()))
	return clock
}

func TestRunsGetTheTimeTheyWereDue(t *testing.T) {
	service := NewCronService(logger.New(), Rules{})
	clock := onFakeClock(service, time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC))
	run := &recordingRun{stubRun: stubRun{&core.Schedule{GUID: "s", RefGUID: "a", RefType: "job", Expression: "CRON_TZ=UTC 0 9 * * *"}}}
	if err := service.Add(run); err != nil {
		t.Fatal(err)
	}
	service.Start()
	clock.BlockUntil(1)
	clock.Advance(time.Hour + 7*time.Second) // the run starts late
	clock.BlockUntil(1)
	<-service.Stop().Done()

	want := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	if len(run.due) != 1 || !run.due[0].Equal(want) {
		t.Errorf("runs were due at %v, want one at %v", run.due, want)
	}
}

// skipLog counts the skipped runs it is told about.
type skipLog struct {
	core.LogService
	skips atomic.Int32
}

func (log *skipLog) Info(tag, message string) {
	if strings.HasPrefix(message, "skip ") {
		log.skips.Add(1)
	}
	log.LogService.Info(tag, message)
}

// Two schedules of one job or call that are due together run it once. Any
// other job, or a call with the job's GUID, still runs.
func TestCoincidingSchedulesRunOnce(t *testing.T) {
	for _, tt := range []struct {
		refType, refGUID string
		runs             int
	}{
		{"job", "a", 3},
		{"job", "b", 4},
		{"call", "a", 4},
	} {
		t.Run(tt.refType+" "+tt.refGUID, func(t *testing.T) {
			log := &skipLog{LogService: logger.New()}
			service := NewCronService(log, Rules{})
			clock := onFakeClock(service, time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC))
			first := &recordingRun{stubRun: stubRun{&core.Schedule{GUID: "s1", RefType: "job", RefGUID: "a", Expression: "CRON_TZ=UTC 0 9,10 * * *"}}}
			second := &recordingRun{stubRun: stubRun{&core.Schedule{GUID: "s2", RefType: tt.refType, RefGUID: tt.refGUID, Expression: "CRON_TZ=UTC 0 9,11 * * *"}}}
			for _, run := range []core.Runnable{first, second} {
				if err := service.Add(run); err != nil {
					t.Fatal(err)
				}
			}
			service.Start()
			for range 4 {
				clock.BlockUntil(1)
				clock.Advance(time.Hour)
			}
			clock.BlockUntil(1)
			<-service.Stop().Done()

			if runs := len(first.due) + len(second.due); runs != tt.runs {
				t.Errorf("%d runs, want %d: %v and %v", runs, tt.runs, first.due, second.due)
			}
			if skips := int(log.skips.Load()); skips != 4-tt.runs {
				t.Errorf("logged %d skipped runs, want %d", skips, 4-tt.runs)
			}
		})
	}
}

func TestAddRejectsOnlyParseErrors(t *testing.T) {
	service := NewCronService(logger.New(), Rules{MinInterval: time.Hour})
	ok := []string{"H(15-45) 2 * * *", "0 0 30 2 *", "*/5 * * * *"} // the last two break a policy rule
	for i, expr := range ok {
		s := &core.Schedule{GUID: string(rune('a' + i)), RefGUID: "job-guid-A", Expression: expr}
		if err := service.Add(stubRun{s}); err != nil {
			t.Errorf("%q: %v", expr, err)
		}
	}
	if err := service.Add(stubRun{&core.Schedule{GUID: "z", Expression: "60 * * * *"}}); !errors.Is(err, core.ErrInvalidSchedule) {
		t.Errorf("60 * * * *: want an error wrapping ErrInvalidSchedule, got %v", err)
	}
	err := service.Add(stubRun{&core.Schedule{GUID: "z", Expression: "60 25 * * *"}})
	if err == nil || !strings.Contains(err.Error(), "minute: 60") || !strings.Contains(err.Error(), "hour: 25") {
		t.Errorf("60 25 * * *: want an error that names both mistakes, got %v", err)
	}
	if service.Count() != len(ok) {
		t.Errorf("registered %d entries, want %d", service.Count(), len(ok))
	}
}

// Validate ≡ create: Add registers the schedule Analyze computed the runs
// from, with the same H key.
func TestAddMatchesAnalyze(t *testing.T) {
	service := NewCronService(logger.New(), Rules{})
	s := &core.Schedule{GUID: "s1", RefGUID: "job-guid-A", Expression: "H(15-45) 2 * * MON-FRI"}
	if err := service.Add(stubRun{s}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	want := service.Analyze(s.Expression, s.RefGUID, 5, 0, time.Time{}).NextRuns
	got := cron.NextN(service.Entry(service.mapping["s1"]).Schedule, now, 5)
	if len(want) != 5 || len(got) != len(want) {
		t.Fatalf("got %d registered and %d validated runs, want 5 of each", len(got), len(want))
	}
	for i := range want {
		if !got[i].Equal(want[i]) {
			t.Errorf("run %d: registered %v, validated %v", i, got[i], want[i])
		}
	}
}

// Adding a schedule that is already in cron replaces its entry, so a
// schedule can never fire twice per tick or leave an entry that Delete
// cannot reach.
func TestAddReplacesAnExistingEntry(t *testing.T) {
	service := NewCronService(logger.New(), Rules{})
	schedule := &core.Schedule{GUID: "a", RefGUID: "job-guid-A", Expression: "0 2 * * *"}

	for i := 0; i < 2; i++ {
		if err := service.Add(stubRun{schedule}); err != nil {
			t.Fatal(err)
		}
	}
	if n := service.Count(); n != 1 {
		t.Errorf("cron holds %d entries after adding one schedule twice, want 1", n)
	}

	if err := service.Delete(stubRun{schedule}); err != nil {
		t.Fatal(err)
	}
	if n := service.Count(); n != 0 {
		t.Errorf("cron holds %d entries after the delete, want 0", n)
	}
}
