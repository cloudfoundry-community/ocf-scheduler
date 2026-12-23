package cf_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudfoundry/go-cfclient/v3/resource"

	"github.com/cloudfoundry-community/ocf-scheduler/cf"
	"github.com/cloudfoundry-community/ocf-scheduler/core"
	"github.com/cloudfoundry-community/ocf-scheduler/mock"
)

// resumedTaskClient reports one of states on each GetTask, or fails for the
// state "unavailable", and no longer knows the task after the last one. It
// creates no task: settling a run must never start it again.
type resumedTaskClient struct {
	*mock.CFClient
	t      *testing.T
	states []string
	asked  []string
}

func (client *resumedTaskClient) CreateTask(context.Context, string, *resource.TaskCreate) (*resource.Task, error) {
	client.t.Error("settling a run created a task")
	return nil, errors.New("no")
}

func (client *resumedTaskClient) GetTask(_ context.Context, guid string) (*resource.Task, error) {
	client.asked = append(client.asked, guid)
	if len(client.asked) > len(client.states) {
		return nil, resource.CloudFoundryError{Code: 10010, Title: "CF-ResourceNotFound", Detail: "Task not found"}
	}
	state := client.states[len(client.asked)-1]
	if state == "unavailable" {
		return nil, errors.New("cloud controller unavailable")
	}
	return &resource.Task{State: state, Resource: resource.Resource{GUID: guid}}, nil
}

// A run that a stopped scheduler left PENDING gets an outcome: the one of its
// task, or a failure that says the outcome is not known.
func TestRunService_Settle(t *testing.T) {
	defer cf.SetTaskPollInterval(time.Millisecond)()

	const interrupted = "the scheduler stopped during this run, so its outcome is not known"
	started := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name, refType, taskGUID string
		states                  []string
		wantState, wantMessage  string
		started                 time.Time
	}{
		{"the task ended meanwhile", "job", "task-guid", []string{"SUCCEEDED"}, "SUCCEEDED", "", started},
		{"the task still runs", "job", "task-guid", []string{"RUNNING", "RUNNING", "SUCCEEDED"}, "SUCCEEDED", "", started},
		{"the task failed", "job", "task-guid", []string{"RUNNING", "FAILED"}, "FAILED", "", started},
		{"the task is gone", "job", "task-guid", nil, "FAILED", "cannot get task for the job nightly", started},
		{"cloud controller fails once", "job", "task-guid", []string{"unavailable", "SUCCEEDED"}, "SUCCEEDED", "", started},
		{"a job without a task", "job", "", nil, "FAILED", interrupted, started},
		{"a call", "call", "", nil, "FAILED", interrupted, started},
		{"a run that waited for a worker", "call", "", nil, "FAILED", "the scheduler stopped before this run started, so it did not run", time.Time{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, err := mock.NewCFClient()
			if err != nil {
				t.Fatal(err)
			}
			client := &resumedTaskClient{CFClient: base, t: t, states: tt.states}
			services, execution := newRunServices(t)
			services.Jobs = mock.NewJobService()
			job, err := services.Jobs.Persist(&core.Job{Name: "nightly", AppGUID: "app-guid"})
			if err != nil {
				t.Fatal(err)
			}
			execution.RefType, execution.RefGUID, execution.TaskGUID = tt.refType, job.GUID, tt.taskGUID
			execution.ExecutionStartTime = tt.started

			cf.NewRunService(client).Settle(services, []*core.Execution{execution})

			if execution.State != tt.wantState || !strings.Contains(execution.Message, tt.wantMessage) {
				t.Errorf("the run is %s with message %q, want %s with %q", execution.State, execution.Message, tt.wantState, tt.wantMessage)
			}
			for _, guid := range client.asked {
				if guid != tt.taskGUID {
					t.Errorf("asked for task %q, want %q", guid, tt.taskGUID)
				}
			}
		})
	}
}

// The job can be deleted while its task runs. The run still gets its outcome.
func TestRunService_SettleWithoutTheJob(t *testing.T) {
	base, err := mock.NewCFClient()
	if err != nil {
		t.Fatal(err)
	}
	services, execution := newRunServices(t)
	services.Jobs = mock.NewJobService()
	execution.RefType, execution.RefGUID, execution.TaskGUID = "job", "deleted", "task-guid"

	cf.NewRunService(&resumedTaskClient{CFClient: base, t: t, states: []string{"SUCCEEDED"}}).Settle(services, []*core.Execution{execution})

	if execution.State != "SUCCEEDED" {
		t.Errorf("the run is %s, want SUCCEEDED", execution.State)
	}
}

// Runs left by many restarts add up, and each holds a worker that new runs
// need. One whose task has ended, or is gone, does not wait to ask about it.
func TestRunService_SettleAsksAtOnce(t *testing.T) {
	defer cf.SetTaskPollInterval(time.Minute)()

	for _, states := range [][]string{{"SUCCEEDED"}, nil} {
		base, err := mock.NewCFClient()
		if err != nil {
			t.Fatal(err)
		}
		services, execution := newRunServices(t)
		services.Jobs = mock.NewJobService()
		execution.RefType, execution.TaskGUID = "job", "task-guid"

		done := make(chan struct{})
		go func() {
			defer close(done)
			cf.NewRunService(&resumedTaskClient{CFClient: base, t: t, states: states}).Settle(services, []*core.Execution{execution})
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("states %v: still waiting after 5 seconds", states)
		}
	}
}
