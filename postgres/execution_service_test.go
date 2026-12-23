package postgres

import (
	"testing"
	"time"

	"github.com/ess/testscope"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
)

// Starting a run must not change when it was due.
func TestExecutionService_KeepsWhenARunWasDue(t *testing.T) {
	testscope.SkipUnlessUnit(t)

	service := NewExecutionService(testdb)
	schedule := &core.Schedule{GUID: "schedule-due"}
	due := time.Date(2026, 10, 5, 9, 0, 30, 0, time.UTC)

	execution, err := service.Persist(&core.Execution{RefGUID: "job-due", RefType: "job", ScheduleGUID: schedule.GUID, ScheduledTime: due})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Start(execution); err != nil {
		t.Fatal(err)
	}

	stored := service.BySchedule(schedule)
	if len(stored) != 1 || !stored[0].ScheduledTime.Equal(due) {
		t.Errorf("stored %+v, want one execution due at %v", stored, due)
	}
}
