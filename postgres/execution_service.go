package postgres

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/cloudfoundry-community/ocf-scheduler/core"
)

var executionColumns = []string{
	"guid",                 // CHAR(36) PRIMARY KEY,
	"ref_guid",             // CHAR(36) NOT NULL,
	"ref_type",             // TEXT NOT NULL,
	"task_guid",            // CHAR(36) DEFAULT NULL,
	"schedule_guid",        // CHAR(36) DEFAULT NULL,
	"scheduled_time",       // TIMESTAMP WITH TIME ZONE DEFAULT NULL,
	"message",              // TEXT,
	"state",                // TEXT,
	"execution_start_time", // TIMESTAMP WITH TIME ZONE DEFAULT NULL,
	"execution_end_time",   // TIMESTAMP WITH TIME ZONE DEFAULT NULL
}

type ExecutionService struct {
	db                   *sql.DB
	queryByPrimaryKey    string
	queryByCall          string
	queryByJob           string
	queryBySchedule      string
	insertIntoExecutions string
}

func NewExecutionService(db *sql.DB) *ExecutionService {
	qbpk := "SELECT " + strings.Join(executionColumns, ", ") + " FROM executions WHERE guid = $1"
	qbc := "SELECT " + strings.Join(executionColumns, ", ") + " FROM executions WHERE ref_type = 'call' AND ref_guid = $1"
	qbj := "SELECT " + strings.Join(executionColumns, ", ") + " FROM executions WHERE ref_type = 'job' AND ref_guid = $1"
	qbs := "SELECT " + strings.Join(executionColumns, ", ") + " FROM executions WHERE schedule_guid = $1"
	is := generateInsert("executions", executionColumns)
	return &ExecutionService{
		db:                   db,
		queryByPrimaryKey:    qbpk,
		queryByCall:          qbc,
		queryByJob:           qbj,
		queryBySchedule:      qbs,
		insertIntoExecutions: is,
	}
}

func (service *ExecutionService) Get(guid string) (*core.Execution, error) {
	candidates := service.getCollection(
		service.queryByPrimaryKey, // select * from executions where guid = $1",
		guid,
	)

	if err := expectingOne(len(candidates)); err != nil {
		return nil, err
	}

	return candidates[0], nil
}

func (service *ExecutionService) ByCall(call *core.Call) []*core.Execution {
	return service.getCollection(
		service.queryByCall, // select * from executions where ref_guid = $1 and ref_type = $2
		call.GUID,
	)
}

func (service *ExecutionService) ByJob(job *core.Job) []*core.Execution {
	return service.getCollection(
		service.queryByJob, // select * from executions where ref_type = $1 and ref_guid = $2
		job.GUID,
	)
}

func (service *ExecutionService) BySchedule(schedule *core.Schedule) []*core.Execution {
	return service.getCollection(
		service.queryBySchedule, // select * from executions where schedule_guid = $1
		schedule.GUID,
	)
}

// Pending lists the runs that have no outcome yet.
func (service *ExecutionService) Pending() ([]*core.Execution, error) {
	pending, err := service.list("SELECT " + strings.Join(executionColumns, ", ") + " FROM executions WHERE state = 'PENDING'")
	for _, execution := range pending {
		// The column pads an empty GUID with spaces.
		execution.TaskGUID = strings.TrimSpace(execution.TaskGUID)
	}
	return pending, err
}

func (service *ExecutionService) Persist(candidate *core.Execution) (*core.Execution, error) {
	guid, err := core.GenGUID()
	if err != nil {
		return nil, fmt.Errorf("could not generate an execution id")
	}

	candidate.GUID = guid
	candidate.State = "PENDING"

	return service.insert(candidate)
}

func (service *ExecutionService) Fail(execution *core.Execution) (*core.Execution, error) {
	return service.finish(execution, "FAILED")
}

func (service *ExecutionService) Success(execution *core.Execution) (*core.Execution, error) {
	return service.finish(execution, "SUCCEEDED")
}

func (service *ExecutionService) UpdateTaskGUID(execution *core.Execution, guid string) (*core.Execution, error) {
	execution.TaskGUID = guid

	return service.update(execution)
}

func (service *ExecutionService) UpdateMessage(execution *core.Execution, message string) (*core.Execution, error) {
	execution.Message = message

	return service.update(execution)
}

func (service *ExecutionService) Start(execution *core.Execution) (*core.Execution, error) {
	execution.ExecutionStartTime = time.Now().UTC()

	return service.update(execution)
}

func (service *ExecutionService) getCollection(query string, args ...any) []*core.Execution {
	collection, _ := service.list(query, args...)
	return collection
}

func (service *ExecutionService) list(query string, args ...any) ([]*core.Execution, error) {
	collection := make([]*core.Execution, 0)

	rows, err := service.db.Query(query, args...)
	if err != nil {
		return collection, err
	}
	defer rows.Close()

	for rows.Next() {
		var guid string
		var refGUID string
		var refType string
		var taskGUID string
		var scheduleGUID string
		var scheduledTime time.Time
		var message string
		var state string
		var executionStartTime time.Time
		var executionEndTime time.Time

		err := rows.Scan(&guid, &refGUID, &refType, &taskGUID, &scheduleGUID, &scheduledTime, &message, &state, &executionStartTime, &executionEndTime)
		if err != nil {
			continue
		}

		candidate := &core.Execution{
			GUID:               guid,
			RefGUID:            refGUID,
			RefType:            refType,
			TaskGUID:           taskGUID,
			ScheduleGUID:       scheduleGUID,
			ScheduledTime:      scheduledTime,
			Message:            message,
			State:              state,
			ExecutionStartTime: executionStartTime,
			ExecutionEndTime:   executionEndTime,
		}

		collection = append(collection, candidate)
	}

	return collection, rows.Err()
}

func (service *ExecutionService) insert(candidate *core.Execution) (*core.Execution, error) {
	err := WithTransaction(service.db, func(tx Transaction) error {
		_, aErr := tx.Exec(
			service.insertIntoExecutions, // insert into executions values($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			candidate.GUID,
			candidate.RefGUID,
			candidate.RefType,
			candidate.TaskGUID,
			candidate.ScheduleGUID,
			candidate.ScheduledTime,
			candidate.Message,
			candidate.State,
			candidate.ExecutionStartTime,
			candidate.ExecutionEndTime,
		)

		return aErr
	})

	if err != nil {
		return nil, err
	}

	return candidate, nil
}

func (service *ExecutionService) update(candidate *core.Execution) (*core.Execution, error) {
	err := WithTransaction(service.db, func(tx Transaction) error {
		_, aErr := tx.Exec(
			"update executions set ref_guid = $2, ref_type = $3, task_guid = $4, schedule_guid = $5, scheduled_time = $6, message = $7, state = $8, execution_start_time = $9, execution_end_time = $10 where guid = $1",
			candidate.GUID,
			candidate.RefGUID,
			candidate.RefType,
			candidate.TaskGUID,
			candidate.ScheduleGUID,
			candidate.ScheduledTime,
			candidate.Message,
			candidate.State,
			candidate.ExecutionStartTime,
			candidate.ExecutionEndTime,
		)

		return aErr
	})

	if err != nil {
		return nil, err
	}

	return candidate, nil
}

func (service *ExecutionService) finish(execution *core.Execution, state string) (*core.Execution, error) {
	execution.ExecutionEndTime = time.Now().UTC()
	execution.State = state

	return service.update(execution)
}

func (service *ExecutionService) CleanupOldExecutions(retentionPeriod time.Duration) ([]map[string]string, error) {
	cutoffTime := time.Now().Add(-retentionPeriod).UTC()
	var deletedExecutions []map[string]string

	err := WithTransaction(service.db, func(tx Transaction) error {
		rows, err := tx.Query(
			"SELECT guid, execution_end_time FROM executions WHERE execution_end_time < $1 AND state IN ('SUCCEEDED', 'FAILED')",
			cutoffTime,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var guid string
			var execution_end_time time.Time
			if err := rows.Scan(&guid, &execution_end_time); err != nil {
				return err
			}
			deletedExecutions = append(deletedExecutions, map[string]string{
				"guid":               guid,
				"execution_end_time": execution_end_time.Format(time.RFC3339),
			})
		}

		_, err = tx.Exec(
			"DELETE FROM executions WHERE execution_end_time < $1 AND state IN ('SUCCEEDED', 'FAILED')",
			cutoffTime,
		)
		return err
	})
	if err != nil {
		return nil, err
	}

	return deletedExecutions, nil
}
