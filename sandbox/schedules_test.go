package sandbox

import (
	"strings"
	"testing"
	"time"

	"github.com/basetenlabs/baseten-go/internal/require"
)

const scheduleRecord = `{"id":"schedule-0","sandbox_name":"sb","type":"CRON","value":"0 8 * * 1-5",` +
	`"input":{"command":"python train.py","name":"train","envs":[{"name":"TOKEN","value":"****","secret":true}],` +
	`"working_dir":"/app","keep_alive":false,"timeout":3600},"max_executions_retained":100,` +
	`"created_at":"2026-12-01T12:00:00Z","updated_at":"2026-12-02T12:00:00Z","created_by":"me","updated_by":"you"}`

func scheduleService(t *testing.T, cp *controlPlane) *ScheduleService {
	t.Helper()
	return cp.client(t, ClientOptions{TeamID: "team-1"}).newSandbox("sb", "https://sb.example").Schedules()
}

func TestScheduleCreate(t *testing.T) {
	t.Run("SendsOnlySetFieldsAndMapsRecord", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("POST", "/v1/sandboxes/instances/sb/schedules", 201, scheduleRecord)
		info, err := scheduleService(t, cp).Create(t.Context(), ScheduleCreateOptions{
			Trigger: ScheduleTrigger{Type: ScheduleTriggerTypeCron, Expression: "0 8 * * 1-5"},
			Input:   ScheduleInput{Command: "python train.py"},
		})
		require.NoError(t, err)
		request := cp.lastRequest(t)
		require.Equal(t, "team_id=team-1", request.query)
		require.Equal(t, `{"input":{"command":"python train.py"},"type":"CRON","value":"0 8 * * 1-5"}`, request.body)

		require.Equal(t, "schedule-0", info.ID)
		require.Equal(t, "sb", info.SandboxName)
		require.Equal(t, ScheduleTrigger{Type: ScheduleTriggerTypeCron, Expression: "0 8 * * 1-5"}, info.Trigger)
		require.Equal(t, "python train.py", info.Input.Command)
		require.Equal(t, "train", info.Input.Name)
		require.MapEqual(t, info.Input.Envs, "TOKEN", EnvValue{Value: "****"})
		require.Equal(t, "/app", info.Input.WorkingDir)
		require.True(t, info.Input.KeepAlive != nil && !*info.Input.KeepAlive, "KeepAlive %v", info.Input.KeepAlive)
		require.Equal(t, time.Hour, info.Input.Timeout)
		require.Equal(t, 100, info.MaxExecutionsRetained)
		require.True(t, info.CreatedAt.Equal(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)), "CreatedAt %v", info.CreatedAt)
		require.True(t, info.UpdatedAt.Equal(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)), "UpdatedAt %v", info.UpdatedAt)
		require.Equal(t, "me", info.CreatedBy)
		require.Equal(t, "you", info.UpdatedBy)
	})

	t.Run("AllFields", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("POST", "/v1/sandboxes/instances/sb/schedules", 201, scheduleRecord)
		keepAlive := false
		_, err := scheduleService(t, cp).Create(t.Context(), ScheduleCreateOptions{
			Trigger: ScheduleTrigger{Type: ScheduleTriggerTypeAt, At: time.Date(2027, 1, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))},
			Input: ScheduleInput{
				Command:    "run",
				Name:       "job",
				Envs:       map[string]EnvValue{"B": {Value: "2", NonSecret: true}, "A": {Value: "1"}},
				WorkingDir: "/w",
				KeepAlive:  &keepAlive,
				Timeout:    1500 * time.Millisecond,
			},
			MaxExecutionsRetained: 5,
		})
		require.NoError(t, err)
		// The time goes out in UTC, envs sorted by name, the timeout rounded up
		// to whole seconds.
		require.Equal(t,
			`{"input":{"command":"run","envs":[{"name":"A","secret":true,"value":"1"},{"name":"B","secret":false,"value":"2"}],"keep_alive":false,"name":"job","timeout":2,"working_dir":"/w"},`+
				`"max_executions_retained":5,"type":"AT","value":"2027-01-01T09:00:00Z"}`,
			cp.lastRequest(t).body)
	})

	t.Run("SleepAndNoTimeout", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("POST", "/v1/sandboxes/instances/sb/schedules", 201, scheduleRecord)
		_, err := scheduleService(t, cp).Create(t.Context(), ScheduleCreateOptions{
			Trigger: ScheduleTrigger{Type: ScheduleTriggerTypeSleep, After: 30 * time.Minute},
			Input:   ScheduleInput{Command: "run", Timeout: -1},
		})
		require.NoError(t, err)
		require.Equal(t, `{"input":{"command":"run","timeout":0},"type":"SLEEP","value":"1800000ms"}`, cp.lastRequest(t).body)
	})

	t.Run("UnknownTriggerTypeSendsValue", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("POST", "/v1/sandboxes/instances/sb/schedules", 201, scheduleRecord)
		_, err := scheduleService(t, cp).Create(t.Context(), ScheduleCreateOptions{
			Trigger: ScheduleTrigger{Type: "EVERY", Value: "5m"},
			Input:   ScheduleInput{Command: "run"},
		})
		require.NoError(t, err)
		require.Equal(t, `{"input":{"command":"run"},"type":"EVERY","value":"5m"}`, cp.lastRequest(t).body)
	})

	t.Run("InvalidOptionsMakeNoRequest", func(t *testing.T) {
		cron := ScheduleTrigger{Type: ScheduleTriggerTypeCron, Expression: "* * * * *"}
		input := ScheduleInput{Command: "run"}
		for name, tc := range map[string]struct {
			opts ScheduleCreateOptions
			want string
		}{
			"NoType":           {ScheduleCreateOptions{Input: input}, "Trigger.Type is required"},
			"NoExpression":     {ScheduleCreateOptions{Trigger: ScheduleTrigger{Type: ScheduleTriggerTypeCron}, Input: input}, "Trigger.Expression is required"},
			"NoAt":             {ScheduleCreateOptions{Trigger: ScheduleTrigger{Type: ScheduleTriggerTypeAt}, Input: input}, "Trigger.At is required"},
			"NegativeSleep":    {ScheduleCreateOptions{Trigger: ScheduleTrigger{Type: ScheduleTriggerTypeSleep, After: -time.Second}, Input: input}, "Trigger.After must be positive"},
			"UnknownNoValue":   {ScheduleCreateOptions{Trigger: ScheduleTrigger{Type: "EVERY"}, Input: input}, "Trigger.Value is required"},
			"NoCommand":        {ScheduleCreateOptions{Trigger: cron}, "Input.Command is required"},
			"NegativeRetained": {ScheduleCreateOptions{Trigger: cron, Input: input, MaxExecutionsRetained: -1}, "MaxExecutionsRetained must be from 1 to 1000"},
			"TooManyRetained":  {ScheduleCreateOptions{Trigger: cron, Input: input, MaxExecutionsRetained: 1001}, "MaxExecutionsRetained must be from 1 to 1000"},
		} {
			t.Run(name, func(t *testing.T) {
				cp := newControlPlane(t)
				_, err := scheduleService(t, cp).Create(t.Context(), tc.opts)
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.want)
				require.Len(t, cp.requests, 0)
			})
		}
	})
}

func TestScheduleGetInfo(t *testing.T) {
	t.Run("AtTrigger", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("GET", "/v1/sandboxes/instances/sb/schedules/s1", 200,
			`{"id":"s1","sandbox_name":"sb","type":"AT","value":"2027-01-01T09:00:00Z","input":{"command":"run","timeout":0}}`)
		info, err := scheduleService(t, cp).GetInfo(t.Context(), ScheduleGetInfoOptions{ID: "s1"})
		require.NoError(t, err)
		require.Equal(t, ScheduleTriggerTypeAt, info.Trigger.Type)
		require.True(t, info.Trigger.At.Equal(time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)), "At %v", info.Trigger.At)
		// A stored timeout of 0 is no limit, which reads back negative.
		require.True(t, info.Input.Timeout < 0, "Timeout %v", info.Input.Timeout)
		require.True(t, info.Input.KeepAlive == nil, "KeepAlive unset")
		require.True(t, info.Input.Envs == nil, "no envs")
	})

	t.Run("UnknownTriggerTypeKept", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("GET", "/v1/sandboxes/instances/sb/schedules/s1", 200,
			`{"id":"s1","sandbox_name":"sb","type":"EVERY","value":"5m","input":{"command":"run"}}`)
		info, err := scheduleService(t, cp).GetInfo(t.Context(), ScheduleGetInfoOptions{ID: "s1"})
		require.NoError(t, err)
		require.Equal(t, ScheduleTrigger{Type: "EVERY", Value: "5m"}, info.Trigger)
	})

	t.Run("InvalidAtTime", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("GET", "/v1/sandboxes/instances/sb/schedules/s1", 200,
			`{"id":"s1","sandbox_name":"sb","type":"AT","value":"tomorrow","input":{"command":"run"}}`)
		_, err := scheduleService(t, cp).GetInfo(t.Context(), ScheduleGetInfoOptions{ID: "s1"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "not a valid time")
	})
}

func TestScheduleList(t *testing.T) {
	cp := newControlPlane(t)
	cp.respond("GET", "/v1/sandboxes/instances/sb/schedules", 200,
		`{"items":[`+scheduleRecord+`],"pagination":{"has_more":true,"cursor":"c1"}}`)
	cp.respond("GET", "/v1/sandboxes/instances/sb/schedules", 200,
		`{"items":[{"id":"s2","sandbox_name":"sb","type":"CRON","value":"* * * * *","input":{"command":"x"}}],"pagination":{"has_more":false}}`)
	var ids []string
	for info, err := range scheduleService(t, cp).List(t.Context(), ScheduleListOptions{PageSize: 1}) {
		require.NoError(t, err)
		ids = append(ids, info.ID)
	}
	require.Equal(t, "schedule-0,s2", strings.Join(ids, ","))
	require.Equal(t, "limit=1&team_id=team-1", cp.requests[0].query)
	require.Equal(t, "cursor=c1&limit=1&team_id=team-1", cp.requests[1].query)
}

func TestScheduleUpdate(t *testing.T) {
	t.Run("SendsOnlySetFields", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("PATCH", "/v1/sandboxes/instances/sb/schedules/schedule-0", 200, scheduleRecord)
		_, err := scheduleService(t, cp).Update(t.Context(), ScheduleUpdateOptions{
			ID:                    "schedule-0",
			Trigger:               &ScheduleTrigger{Type: ScheduleTriggerTypeCron, Expression: "0 9 * * *"},
			MaxExecutionsRetained: 10,
		})
		require.NoError(t, err)
		require.Equal(t, `{"max_executions_retained":10,"type":"CRON","value":"0 9 * * *"}`, cp.lastRequest(t).body)
	})

	t.Run("InputReplacesWhole", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("PATCH", "/v1/sandboxes/instances/sb/schedules/schedule-0", 200, scheduleRecord)
		_, err := scheduleService(t, cp).Update(t.Context(), ScheduleUpdateOptions{
			ID:    "schedule-0",
			Input: &ScheduleInput{Command: "run", Envs: map[string]EnvValue{"TOKEN": {Value: "****"}}},
		})
		require.NoError(t, err)
		require.Equal(t, `{"input":{"command":"run","envs":[{"name":"TOKEN","secret":true,"value":"****"}]}}`, cp.lastRequest(t).body)
	})

	t.Run("EmptyOptionsSendEmptyBody", func(t *testing.T) {
		cp := newControlPlane(t)
		cp.respond("PATCH", "/v1/sandboxes/instances/sb/schedules/schedule-0", 200, scheduleRecord)
		_, err := scheduleService(t, cp).Update(t.Context(), ScheduleUpdateOptions{ID: "schedule-0"})
		require.NoError(t, err)
		require.Equal(t, `{}`, cp.lastRequest(t).body)
	})
}

func TestScheduleDelete(t *testing.T) {
	cp := newControlPlane(t)
	cp.respond("DELETE", "/v1/sandboxes/instances/sb/schedules/schedule-0", 200, scheduleRecord)
	info, err := scheduleService(t, cp).Delete(t.Context(), ScheduleDeleteOptions{ID: "schedule-0"})
	require.NoError(t, err)
	require.Equal(t, "schedule-0", info.ID)
}

func TestScheduleListExecutions(t *testing.T) {
	cp := newControlPlane(t)
	cp.respond("GET", "/v1/sandboxes/instances/sb/schedule_executions", 200,
		`{"items":[{"id":"42","schedule_id":"schedule-0","sandbox_name":"sb","status":"FAILED","status_code":404,`+
			`"executed_at":"2026-12-03T08:00:00Z","process_name":"train-42","error":"not accepted","timeout":0}],"pagination":{"has_more":false}}`)
	var executions []*ScheduleExecutionInfo
	for execution, err := range scheduleService(t, cp).ListExecutions(t.Context(), ScheduleListExecutionsOptions{ScheduleID: "schedule-0"}) {
		require.NoError(t, err)
		executions = append(executions, execution)
	}
	require.Equal(t, "schedule_id=schedule-0&team_id=team-1", cp.lastRequest(t).query)
	require.Len(t, executions, 1)
	execution := executions[0]
	require.Equal(t, "42", execution.ID)
	require.Equal(t, "schedule-0", execution.ScheduleID)
	require.Equal(t, "sb", execution.SandboxName)
	require.Equal(t, ScheduleExecutionStatusFailed, execution.Status)
	require.Equal(t, 404, execution.StatusCode)
	require.True(t, execution.ExecutedAt.Equal(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)), "ExecutedAt %v", execution.ExecutedAt)
	require.Equal(t, "train-42", execution.ProcessName)
	require.Equal(t, "not accepted", execution.Error)
	require.True(t, execution.Timeout < 0, "Timeout %v", execution.Timeout)
}

func TestSchedulesWithoutSandboxName(t *testing.T) {
	cp := newControlPlane(t)
	sb, err := cp.client(t, ClientOptions{}).SandboxFromURL(SandboxFromURLOptions{URL: "https://sb.example"})
	require.NoError(t, err)
	schedules := sb.Schedules()
	ctx := t.Context()
	errs := map[string]error{}
	_, errs["Create"] = schedules.Create(ctx, ScheduleCreateOptions{
		Trigger: ScheduleTrigger{Type: ScheduleTriggerTypeCron, Expression: "* * * * *"},
		Input:   ScheduleInput{Command: "run"},
	})
	_, errs["GetInfo"] = schedules.GetInfo(ctx, ScheduleGetInfoOptions{ID: "s1"})
	_, errs["Update"] = schedules.Update(ctx, ScheduleUpdateOptions{ID: "s1"})
	_, errs["Delete"] = schedules.Delete(ctx, ScheduleDeleteOptions{ID: "s1"})
	for _, err := range schedules.List(ctx, ScheduleListOptions{}) {
		errs["List"] = err
	}
	for _, err := range schedules.ListExecutions(ctx, ScheduleListExecutionsOptions{}) {
		errs["ListExecutions"] = err
	}
	require.Equal(t, 6, len(errs))
	for name, err := range errs {
		require.True(t, err != nil && strings.Contains(err.Error(), "schedules need the sandbox's name"), "%s: got %v", name, err)
	}
	require.Len(t, cp.requests, 0)
}
