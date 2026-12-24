package sandbox

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/basetenlabs/baseten-go/client/managementapi"
)

// ScheduleService runs commands in a sandbox on a schedule: repeatedly on a
// cron expression, or once at a time or after a delay. The sandbox is started
// if it is on standby. Get it from [Sandbox.Schedules]. Schedules need the
// sandbox's name, so every call fails on a Sandbox from
// [Client.SandboxFromURL].
type ScheduleService struct {
	sandbox *Sandbox
}

// ScheduleTriggerType is when a schedule runs its command. Other values may be
// added, so do not treat the constants as exhaustive.
type ScheduleTriggerType string

// Values for ScheduleTriggerType.
const (
	// ScheduleTriggerTypeCron runs the command repeatedly, on
	// [ScheduleTrigger.Expression].
	ScheduleTriggerTypeCron ScheduleTriggerType = "CRON"

	// ScheduleTriggerTypeAt runs the command once, at [ScheduleTrigger.At].
	ScheduleTriggerTypeAt ScheduleTriggerType = "AT"

	// ScheduleTriggerTypeSleep runs the command once, [ScheduleTrigger.After]
	// the schedule is created or updated. The server stores it as
	// [ScheduleTriggerTypeAt] the time it resolves to, so it reads back as
	// that.
	ScheduleTriggerTypeSleep ScheduleTriggerType = "SLEEP"
)

// ScheduleTrigger is when a schedule runs its command. Times are in UTC.
type ScheduleTrigger struct {
	// Type is the kind of trigger, which decides whether Expression, At, or
	// After applies. Required.
	Type ScheduleTriggerType

	// Expression is the 5-field cron expression, in UTC, for
	// [ScheduleTriggerTypeCron], such as "0 8 * * 1-5".
	Expression string

	// At is the future time for [ScheduleTriggerTypeAt].
	At time.Time

	// After is the delay for [ScheduleTriggerTypeSleep].
	After time.Duration

	// Value is the trigger's value as the server has it, for a Type this
	// package does not know. It is sent as is for such a Type, and ignored
	// for the others.
	Value string
}

// ScheduleInput is the command a schedule runs in the sandbox.
type ScheduleInput struct {
	// Command is the shell command to run. Required.
	Command string

	// Name names the process each run starts, suffixed with the run's ID.
	// Empty uses the schedule's ID.
	Name string

	// Envs are the process's environment variables, by name. Every value is
	// stored encrypted and reads back as "****" and secret, whatever
	// [EnvValue.NonSecret] was sent; sending "****" back in
	// [ScheduleService.Update] keeps the stored value.
	Envs map[string]EnvValue

	// WorkingDir is the directory to run the command in.
	WorkingDir string

	// KeepAlive keeps the sandbox from going on standby while the process
	// runs. Nil uses the server's default, true.
	KeepAlive *bool

	// Timeout kills the process after this long, rounded up to whole seconds.
	// Zero uses the server's default of 10 minutes, and a negative value means
	// no limit, which is also how a schedule without one reads back.
	Timeout time.Duration
}

// ScheduleInfo is a schedule's record.
type ScheduleInfo struct {
	// ID is the schedule's identifier, unique in its sandbox.
	ID string

	// SandboxName is the name of the sandbox the schedule runs in.
	SandboxName string

	// Trigger is when the schedule runs. A [ScheduleTriggerTypeSleep]
	// schedule reads back as [ScheduleTriggerTypeAt].
	Trigger ScheduleTrigger

	// Input is the command the schedule runs. Environment variable values
	// read back as "****".
	Input ScheduleInput

	// MaxExecutionsRetained is how many past runs of the schedule are kept
	// and listed. It does not limit how many times the schedule runs.
	MaxExecutionsRetained int

	// CreatedAt is when the schedule was created.
	CreatedAt time.Time

	// UpdatedAt is when the schedule was last created or changed.
	UpdatedAt time.Time

	// CreatedBy is who created the schedule, empty for schedules created
	// before the server recorded it.
	CreatedBy string

	// UpdatedBy is who last created or changed the schedule, empty for
	// schedules not changed since the server recorded it.
	UpdatedBy string
}

// ScheduleExecutionStatus is whether the sandbox accepted a scheduled
// command, not whether the command succeeded. Other values may be added, so
// do not treat the constants as exhaustive.
type ScheduleExecutionStatus string

// Values for ScheduleExecutionStatus.
const (
	ScheduleExecutionStatusSucceeded ScheduleExecutionStatus = "SUCCEEDED"
	ScheduleExecutionStatusFailed    ScheduleExecutionStatus = "FAILED"
)

// ScheduleExecutionInfo is one run of a schedule.
type ScheduleExecutionInfo struct {
	// ID is the run's identifier, unique in its schedule.
	ID string

	// ScheduleID is the identifier of the schedule the run belongs to.
	ScheduleID string

	// SandboxName is the name of the sandbox the command ran in.
	SandboxName string

	// Status is whether the sandbox accepted the command.
	Status ScheduleExecutionStatus

	// StatusCode is the HTTP status the sandbox answered when the command was
	// submitted, 0 when it could not be reached.
	StatusCode int

	// ExecutedAt is when the command was submitted.
	ExecutedAt time.Time

	// ProcessName is the name of the process the run started. Read its
	// outcome with [ProcessService.Get] or its logs with
	// [ProcessService.Logs].
	ProcessName string

	// Error is why the command was not accepted, empty when it was.
	Error string

	// Timeout is how long the run's process may run. Negative means no
	// limit, and zero that the server did not say.
	Timeout time.Duration
}

// ScheduleCreateOptions are the options for [ScheduleService.Create].
type ScheduleCreateOptions struct {
	// Trigger is when the schedule runs. Required.
	Trigger ScheduleTrigger

	// Input is the command the schedule runs. Its Command is required.
	Input ScheduleInput

	// MaxExecutionsRetained is how many past runs of the schedule are kept and
	// listed; recording a new run beyond it deletes the oldest. It does not
	// limit how many times the schedule runs. Zero uses the server's default
	// of 100, which suits most schedules; at most 1000.
	MaxExecutionsRetained int
}

// Create creates a schedule. A one-time schedule is removed once it has run,
// and its runs stay listed. A sandbox holds at most 100 schedules.
func (s *ScheduleService) Create(ctx context.Context, opts ScheduleCreateOptions) (*ScheduleInfo, error) {
	if err := s.sandbox.checkName("schedules"); err != nil {
		return nil, err
	}
	triggerType, value, err := scheduleTriggerToAPI(opts.Trigger)
	if err != nil {
		return nil, err
	}
	input, err := scheduleInputToAPI(opts.Input)
	if err != nil {
		return nil, err
	}
	if err := checkMaxExecutionsRetained(opts.MaxExecutionsRetained); err != nil {
		return nil, err
	}
	c := s.sandbox.client
	created, err := c.api.CreateSandboxSchedule(ctx, s.sandbox.name, managementapi.CreateSandboxScheduleParams{TeamId: c.teamID()}, managementapi.CreateSandboxScheduleRequest{
		Type:                  triggerType,
		Value:                 value,
		Input:                 input,
		MaxExecutionsRetained: optional(opts.MaxExecutionsRetained),
	})
	if err != nil {
		return nil, controlPlaneError(err)
	}
	return scheduleInfoResult(created)
}

// ScheduleGetInfoOptions are the options for [ScheduleService.GetInfo].
type ScheduleGetInfoOptions struct {
	// ID is the schedule's identifier. Required.
	ID string
}

// GetInfo gets a schedule's record.
func (s *ScheduleService) GetInfo(ctx context.Context, opts ScheduleGetInfoOptions) (*ScheduleInfo, error) {
	if err := s.sandbox.checkName("schedules"); err != nil {
		return nil, err
	}
	if opts.ID == "" {
		return nil, errors.New("ID is required")
	}
	c := s.sandbox.client
	schedule, err := c.api.GetSandboxSchedule(ctx, s.sandbox.name, opts.ID, managementapi.GetSandboxScheduleParams{TeamId: c.teamID()})
	if err != nil {
		return nil, controlPlaneError(err)
	}
	return scheduleInfoResult(schedule)
}

// ScheduleListOptions are the options for [ScheduleService.List].
type ScheduleListOptions struct {
	// PageSize is how many schedules each underlying request fetches. Zero
	// uses the server's default.
	PageSize int
}

// List lists the sandbox's schedules, newest first, fetching further pages as
// iteration reaches them. An error is yielded as the second value and ends
// the iteration.
func (s *ScheduleService) List(ctx context.Context, opts ScheduleListOptions) iter.Seq2[*ScheduleInfo, error] {
	return func(yield func(*ScheduleInfo, error) bool) {
		if err := s.sandbox.checkName("schedules"); err != nil {
			yield(nil, err)
			return
		}
		c := s.sandbox.client
		params := managementapi.ListSandboxSchedulesParams{
			TeamId: c.teamID(),
			Limit:  optional(opts.PageSize),
		}
		paginate(yield, "schedule list", func(cursor *string) ([]managementapi.SandboxSchedule, managementapi.SandboxApiPagination, error) {
			params.Cursor = cursor
			page, err := c.api.ListSandboxSchedules(ctx, s.sandbox.name, params)
			if err != nil {
				return nil, managementapi.SandboxApiPagination{}, err
			}
			return page.Items, page.Pagination, nil
		}, scheduleInfoFromAPI)
	}
}

// ScheduleUpdateOptions are the options for [ScheduleService.Update]. Unset
// fields stay unchanged.
type ScheduleUpdateOptions struct {
	// ID is the schedule's identifier. Required.
	ID string

	// Trigger replaces when the schedule runs. Nil leaves it unchanged.
	Trigger *ScheduleTrigger

	// Input replaces the whole command, so fields left out return to their
	// defaults. An environment variable sent back with its "****" value from
	// [ScheduleInfo.Input] keeps its stored value. Nil leaves it unchanged.
	Input *ScheduleInput

	// MaxExecutionsRetained replaces how many past runs are kept; lowering it
	// deletes the oldest runs beyond the new value. Zero leaves it unchanged;
	// at most 1000.
	MaxExecutionsRetained int
}

// Update updates a schedule and returns its new record.
func (s *ScheduleService) Update(ctx context.Context, opts ScheduleUpdateOptions) (*ScheduleInfo, error) {
	if err := s.sandbox.checkName("schedules"); err != nil {
		return nil, err
	}
	if opts.ID == "" {
		return nil, errors.New("ID is required")
	}
	if err := checkMaxExecutionsRetained(opts.MaxExecutionsRetained); err != nil {
		return nil, err
	}
	request := managementapi.UpdateSandboxScheduleRequest{MaxExecutionsRetained: optional(opts.MaxExecutionsRetained)}
	if opts.Trigger != nil {
		triggerType, value, err := scheduleTriggerToAPI(*opts.Trigger)
		if err != nil {
			return nil, err
		}
		request.Type = &triggerType
		request.Value = &value
	}
	if opts.Input != nil {
		input, err := scheduleInputToAPI(*opts.Input)
		if err != nil {
			return nil, err
		}
		request.Input = &input
	}
	c := s.sandbox.client
	updated, err := c.api.UpdateSandboxSchedule(ctx, s.sandbox.name, opts.ID, managementapi.UpdateSandboxScheduleParams{TeamId: c.teamID()}, request)
	if err != nil {
		return nil, controlPlaneError(err)
	}
	return scheduleInfoResult(updated)
}

// ScheduleDeleteOptions are the options for [ScheduleService.Delete].
type ScheduleDeleteOptions struct {
	// ID is the schedule's identifier. Required.
	ID string
}

// Delete stops and deletes a schedule, and returns its record. Its runs stay
// listed until they expire.
func (s *ScheduleService) Delete(ctx context.Context, opts ScheduleDeleteOptions) (*ScheduleInfo, error) {
	if err := s.sandbox.checkName("schedules"); err != nil {
		return nil, err
	}
	if opts.ID == "" {
		return nil, errors.New("ID is required")
	}
	c := s.sandbox.client
	deleted, err := c.api.DeleteSandboxSchedule(ctx, s.sandbox.name, opts.ID, managementapi.DeleteSandboxScheduleParams{TeamId: c.teamID()})
	if err != nil {
		return nil, controlPlaneError(err)
	}
	return scheduleInfoResult(deleted)
}

// ScheduleListExecutionsOptions are the options for
// [ScheduleService.ListExecutions].
type ScheduleListExecutionsOptions struct {
	// ScheduleID keeps only the runs of this schedule. Empty lists the runs of
	// every schedule of the sandbox.
	ScheduleID string

	// PageSize is how many runs each underlying request fetches. Zero uses the
	// server's default.
	PageSize int
}

// ListExecutions lists the runs of the sandbox's schedules, newest first,
// fetching further pages as iteration reaches them. An error is yielded as
// the second value and ends the iteration.
func (s *ScheduleService) ListExecutions(ctx context.Context, opts ScheduleListExecutionsOptions) iter.Seq2[*ScheduleExecutionInfo, error] {
	return func(yield func(*ScheduleExecutionInfo, error) bool) {
		if err := s.sandbox.checkName("schedules"); err != nil {
			yield(nil, err)
			return
		}
		c := s.sandbox.client
		params := managementapi.ListSandboxScheduleExecutionsParams{
			TeamId:     c.teamID(),
			ScheduleId: optional(opts.ScheduleID),
			Limit:      optional(opts.PageSize),
		}
		paginate(yield, "schedule execution list", func(cursor *string) ([]managementapi.SandboxScheduleExecution, managementapi.SandboxApiPagination, error) {
			params.Cursor = cursor
			page, err := c.api.ListSandboxScheduleExecutions(ctx, s.sandbox.name, params)
			if err != nil {
				return nil, managementapi.SandboxApiPagination{}, err
			}
			return page.Items, page.Pagination, nil
		}, scheduleExecutionInfoFromAPI)
	}
}

// Checked here, since a negative value would otherwise be dropped as unset
// and the server would silently keep its default.
// maxScheduleExecutionsRetained is the most past runs a request may ask to keep.
const maxScheduleExecutionsRetained = 1000

func checkMaxExecutionsRetained(value int) error {
	if value < 0 || value > maxScheduleExecutionsRetained {
		return fmt.Errorf("MaxExecutionsRetained must be from 1 to %d, or 0 to leave it unset, got %d", maxScheduleExecutionsRetained, value)
	}
	return nil
}

func scheduleTriggerToAPI(trigger ScheduleTrigger) (managementapi.SandboxScheduleType, string, error) {
	triggerType := managementapi.SandboxScheduleType(trigger.Type)
	switch trigger.Type {
	case "":
		return "", "", errors.New("Trigger.Type is required")
	case ScheduleTriggerTypeCron:
		if trigger.Expression == "" {
			return "", "", errors.New("Trigger.Expression is required for a CRON trigger")
		}
		return triggerType, trigger.Expression, nil
	case ScheduleTriggerTypeAt:
		if trigger.At.IsZero() {
			return "", "", errors.New("Trigger.At is required for an AT trigger")
		}
		return triggerType, trigger.At.UTC().Format(time.RFC3339Nano), nil
	case ScheduleTriggerTypeSleep:
		// Checked here, since zero or a negative delay would otherwise be sent
		// and run the command at once.
		if trigger.After <= 0 {
			return "", "", fmt.Errorf("Trigger.After must be positive for a SLEEP trigger, got %v", trigger.After)
		}
		return triggerType, formatDuration(trigger.After), nil
	default:
		if trigger.Value == "" {
			return "", "", fmt.Errorf("Trigger.Value is required for a %s trigger", trigger.Type)
		}
		return triggerType, trigger.Value, nil
	}
}

func scheduleTriggerFromAPI(schedule *managementapi.SandboxSchedule) (ScheduleTrigger, error) {
	trigger := ScheduleTrigger{Type: ScheduleTriggerType(schedule.Type)}
	var err error
	switch trigger.Type {
	case ScheduleTriggerTypeCron:
		trigger.Expression = schedule.Value
	case ScheduleTriggerTypeAt:
		if trigger.At, err = time.Parse(time.RFC3339Nano, schedule.Value); err != nil {
			return ScheduleTrigger{}, fmt.Errorf("schedule %s AT trigger is not a valid time: %q", schedule.Id, schedule.Value)
		}
	case ScheduleTriggerTypeSleep:
		if trigger.After, err = parseDuration(schedule.Value, "schedule "+schedule.Id+" SLEEP trigger"); err != nil {
			return ScheduleTrigger{}, err
		}
	default:
		// A newer server may send a type this package does not know, kept as
		// is so one such schedule does not break a listing.
		trigger.Value = schedule.Value
	}
	return trigger, nil
}

func scheduleInputToAPI(input ScheduleInput) (managementapi.SandboxScheduleInput, error) {
	if input.Command == "" {
		return managementapi.SandboxScheduleInput{}, errors.New("Input.Command is required")
	}
	result := managementapi.SandboxScheduleInput{
		Command:    input.Command,
		Name:       optional(input.Name),
		Envs:       envsToAPI(input.Envs),
		WorkingDir: optional(input.WorkingDir),
		KeepAlive:  input.KeepAlive,
	}
	switch {
	case input.Timeout < 0:
		result.Timeout = new(0)
	case input.Timeout > 0:
		result.Timeout = optional(int((input.Timeout + time.Second - 1) / time.Second))
	}
	return result, nil
}

func scheduleInputFromAPI(input *managementapi.SandboxScheduleInput) ScheduleInput {
	result := ScheduleInput{
		Command:    input.Command,
		Name:       deref(input.Name),
		WorkingDir: deref(input.WorkingDir),
		KeepAlive:  input.KeepAlive,
		Timeout:    scheduleTimeoutFromAPI(input.Timeout),
	}
	if input.Envs != nil {
		result.Envs = envsFromAPI(*input.Envs)
	}
	return result
}

// scheduleTimeoutFromAPI converts a timeout in seconds, where 0 means no
// limit, to a duration where a negative value does, as in [ScheduleInput].
func scheduleTimeoutFromAPI(seconds *int) time.Duration {
	switch {
	case seconds == nil:
		return 0
	case *seconds == 0:
		return -1
	default:
		return time.Duration(*seconds) * time.Second
	}
}

func scheduleInfoResult(schedule *managementapi.SandboxSchedule) (*ScheduleInfo, error) {
	info, err := scheduleInfoFromAPI(schedule)
	if err != nil {
		return nil, err
	}
	return &info, nil
}

func scheduleInfoFromAPI(schedule *managementapi.SandboxSchedule) (ScheduleInfo, error) {
	trigger, err := scheduleTriggerFromAPI(schedule)
	if err != nil {
		return ScheduleInfo{}, err
	}
	return ScheduleInfo{
		ID:                    schedule.Id,
		SandboxName:           schedule.SandboxName,
		Trigger:               trigger,
		Input:                 scheduleInputFromAPI(&schedule.Input),
		MaxExecutionsRetained: deref(schedule.MaxExecutionsRetained),
		CreatedAt:             deref(schedule.CreatedAt),
		UpdatedAt:             deref(schedule.UpdatedAt),
		CreatedBy:             deref(schedule.CreatedBy),
		UpdatedBy:             deref(schedule.UpdatedBy),
	}, nil
}

func scheduleExecutionInfoFromAPI(execution *managementapi.SandboxScheduleExecution) (ScheduleExecutionInfo, error) {
	return ScheduleExecutionInfo{
		ID:          execution.Id,
		ScheduleID:  execution.ScheduleId,
		SandboxName: execution.SandboxName,
		Status:      ScheduleExecutionStatus(execution.Status),
		StatusCode:  deref(execution.StatusCode),
		ExecutedAt:  deref(execution.ExecutedAt),
		ProcessName: deref(execution.ProcessName),
		Error:       deref(execution.Error),
		Timeout:     scheduleTimeoutFromAPI(execution.Timeout),
	}, nil
}
