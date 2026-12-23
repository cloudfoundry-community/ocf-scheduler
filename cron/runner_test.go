package cron

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	cron "github.com/netresearch/go-cron"
)

// scheduled returns the times go-cron's scheduler really runs expression.
func scheduled(t *testing.T, expression string, from time.Time, hours int) []time.Time {
	t.Helper()
	clock := cron.NewFakeClock(from)
	c := cron.New(cron.WithClock(clock), cron.WithParser(cron.FullParser()), cron.WithLocation(time.UTC))
	var mu sync.Mutex
	var ran []time.Time
	if _, err := c.AddJob(expression, cron.FuncJobWithContext(func(ctx context.Context) {
		info, _ := cron.RunInfoFromContext(ctx)
		mu.Lock()
		defer mu.Unlock()
		ran = append(ran, info.ScheduledTime)
	})); err != nil {
		t.Fatal(err)
	}
	c.Start()
	for range hours * 12 {
		clock.BlockUntil(1)
		clock.Advance(5 * time.Minute)
	}
	clock.BlockUntil(1)
	<-c.Stop().Done()
	slices.SortFunc(ran, time.Time.Compare)
	return ran
}

// The run lists follow a copy of go-cron's clock-change rule, which it does
// not export, so compare them with its scheduler across real clock changes.
func TestRunsMatchTheScheduler(t *testing.T) {
	for _, change := range []struct{ zone, from string }{
		{"America/Los_Angeles", "2026-11-01T06:00:00Z"},
		{"America/Los_Angeles", "2027-03-14T06:00:00Z"},
		{"Australia/Lord_Howe", "2027-04-03T11:00:00Z"},
		{"Australia/Lord_Howe", "2026-10-03T11:00:00Z"},
		{"America/Santiago", "2027-04-04T00:00:00Z"},
		{"America/Santiago", "2027-09-05T00:00:00Z"},
		{"Antarctica/Troll", "2026-10-24T21:00:00Z"},
	} {
		from, err := time.Parse(time.RFC3339, change.from)
		if err != nil {
			t.Fatal(err)
		}
		for _, minute := range []string{"0", "30", "0,30", "15,45", "*/20", "*/5", "0,45"} {
			for _, hour := range []string{"0", "1", "2", "3", "0,1", "1,2", "1-3", "*/2", "0,23", "*"} {
				expression := fmt.Sprintf("CRON_TZ=%s %s %s * * *", change.zone, minute, hour)
				t.Run(expression, func(t *testing.T) {
					t.Parallel()
					const hours = 8
					want := scheduled(t, expression, from, hours)
					end := from.Add(hours * time.Hour)
					r := Analyze(expression, "", MaxRuns, 0, Rules{}, from).Result
					got := slices.DeleteFunc(r.NextRuns, func(run time.Time) bool { return run.After(end) })
					if !slices.EqualFunc(got, want, time.Time.Equal) {
						t.Errorf("next runs\n got %v\nwant %v", got, want)
					}
					r = Analyze(expression, "", 0, MaxRuns, Rules{}, end.Add(time.Second)).Result
					got = slices.DeleteFunc(r.PrevRuns, func(run time.Time) bool { return !run.After(from) })
					slices.Reverse(got)
					if !slices.EqualFunc(got, want, time.Time.Equal) {
						t.Errorf("previous runs\n got %v\nwant %v", got, want)
					}
				})
			}
		}
	}
}
