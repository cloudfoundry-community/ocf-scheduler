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

// Pending finds the runs with no outcome yet. An empty task GUID comes back
// empty, though the column pads it with spaces.
func TestExecutionService_Pending(t *testing.T) {
	testscope.SkipUnlessUnit(t)

	service := NewExecutionService(testdb)
	task := "7c2a1b5e-6a51-4b7e-9d0c-3f1d2e4a5b6c"
	persist := func() *core.Execution {
		execution, err := service.Persist(&core.Execution{RefGUID: "job-pending", RefType: "job"})
		if err != nil {
			t.Fatal(err)
		}
		return execution
	}
	waiting, following, succeeded, failed := persist(), persist(), persist(), persist()
	if _, err := service.UpdateTaskGUID(following, task); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Success(succeeded); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Fail(failed); err != nil {
		t.Fatal(err)
	}

	pending, err := service.Pending()
	if err != nil {
		t.Fatal(err)
	}
	tasks := map[string]string{}
	for _, execution := range pending {
		tasks[execution.GUID] = execution.TaskGUID
		if execution.GUID == waiting.GUID && !execution.ExecutionStartTime.IsZero() {
			t.Errorf("a run that never started has the start time %v", execution.ExecutionStartTime)
		}
	}
	if got, found := tasks[waiting.GUID]; !found || got != "" {
		t.Errorf("the run without a task: found %t, task GUID %q; want it with none", found, got)
	}
	if got := tasks[following.GUID]; got != task {
		t.Errorf("the run with a task has task GUID %q, want %q", got, task)
	}
	for _, done := range []*core.Execution{succeeded, failed} {
		if _, found := tasks[done.GUID]; found {
			t.Errorf("a run that %s is listed as pending", done.State)
		}
	}
}
