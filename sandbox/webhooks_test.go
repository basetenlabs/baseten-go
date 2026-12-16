package sandbox

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/basetenlabs/baseten-go/client/sandboxapi"
	"github.com/basetenlabs/baseten-go/internal/require"
)

const testWebhookSecret = "ssssssssssssssssssssssssssssssss"

// webhookBody returns a process.exited body shaped and serialized as
// sandbox-api sends it, with overrides replacing or, as nil, removing fields.
func webhookBody(t *testing.T, overrides map[string]any) []byte {
	t.Helper()
	fields := map[string]any{
		"type":        "process.exited",
		"sandbox":     "my-sandbox",
		"pid":         "42",
		"name":        "job",
		"command":     "exit 3",
		"exitCode":    3,
		"status":      "failed",
		"startedAt":   "2026-12-14T10:00:00.123456789Z",
		"completedAt": "2026-12-14T10:00:01Z",
		"timestamp":   time.Now().Unix(),
	}
	for key, value := range overrides {
		if value == nil {
			delete(fields, key)
			continue
		}
		fields[key] = value
	}
	body, err := json.Marshal(fields)
	require.NoError(t, err)
	return body
}

// verifySigned verifies body signed with the test secret.
func verifySigned(body []byte, maxAge time.Duration) (*sandboxapi.ProcessWebhookEvent, error) {
	return VerifyProcessWebhookEvent(VerifyProcessWebhookEventOptions{
		Body:      body,
		Signature: SignProcessWebhookEvent(body, testWebhookSecret),
		Secret:    testWebhookSecret,
		MaxAge:    maxAge,
	})
}

func TestWebhookSignatureHeader(t *testing.T) {
	require.Equal(t, "X-BASETEN-SIGNATURE", WebhookSignatureHeader)
}

func TestSignProcessWebhookEvent(t *testing.T) {
	// HMAC-SHA256 of the raw body, hex, with the v1= prefix, as sandbox-api's
	// signCallback computes it. Well-known test vector.
	require.Equal(t, "v1=f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8",
		SignProcessWebhookEvent([]byte("The quick brown fox jumps over the lazy dog"), "key"))
}

func TestVerifyProcessWebhookEvent(t *testing.T) {
	t.Run("VerifiesAndParses", func(t *testing.T) {
		body := webhookBody(t, map[string]any{"timestamp": 1_800_000_000})
		event, err := verifySigned(body, -1)
		require.NoError(t, err)
		kind, err := event.Discriminator()
		require.NoError(t, err)
		require.Equal(t, "process.exited", kind)
		exited, err := event.AsProcessExitedEvent()
		require.NoError(t, err)
		completedAt, sandboxName := "2026-12-14T10:00:01Z", "my-sandbox"
		require.Equal(t, sandboxName, *exited.Sandbox)
		require.Equal(t, completedAt, *exited.CompletedAt)
		exited.Sandbox, exited.CompletedAt = nil, nil
		require.Equal(t, sandboxapi.ProcessExitedEvent{
			Type:      sandboxapi.ProcessExitedEventTypeProcessExited,
			Pid:       "42",
			Name:      "job",
			Command:   "exit 3",
			ExitCode:  3,
			Status:    sandboxapi.ProcessExitedEventStatus_failed,
			StartedAt: "2026-12-14T10:00:00.123456789Z",
			Timestamp: 1_800_000_000,
		}, exited)
		value, err := event.ValueByDiscriminator()
		require.NoError(t, err)
		_, ok := value.(sandboxapi.ProcessExitedEvent)
		require.True(t, ok, "ValueByDiscriminator returned %T", value)

		// The generated union marshals back to the JSON it came from, and a
		// receiver's tests can build one from the typed event.
		out, err := json.Marshal(event)
		require.NoError(t, err)
		require.Equal(t, string(body), string(out))
		var built sandboxapi.ProcessWebhookEvent
		exited.Sandbox, exited.CompletedAt = &sandboxName, &completedAt
		require.NoError(t, built.FromProcessExitedEvent(exited))
		rebuilt, err := json.Marshal(built)
		require.NoError(t, err)
		requireSameJSON(t, body, rebuilt)
	})

	t.Run("AcceptsNullCompletion", func(t *testing.T) {
		body := bytes.Replace(webhookBody(t, nil), []byte(`"completedAt":"2026-12-14T10:00:01Z"`), []byte(`"completedAt":null`), 1)
		event, err := verifySigned(body, 0)
		require.NoError(t, err)
		exited, err := event.AsProcessExitedEvent()
		require.NoError(t, err)
		require.True(t, exited.CompletedAt == nil, "completedAt is %v", exited.CompletedAt)
	})

	t.Run("UnknownEventTypeParses", func(t *testing.T) {
		// A newer sandbox may send event types this SDK does not model yet.
		body := webhookBody(t, map[string]any{"type": "process.started", "exitCode": nil})
		event, err := verifySigned(body, 0)
		require.NoError(t, err)
		kind, err := event.Discriminator()
		require.NoError(t, err)
		require.Equal(t, "process.started", kind)
		out, err := json.Marshal(event)
		require.NoError(t, err)
		require.Equal(t, string(body), string(out))
	})

	t.Run("AcceptsAnyMatchingSignatureOfSeveral", func(t *testing.T) {
		body := webhookBody(t, nil)
		_, err := VerifyProcessWebhookEvent(VerifyProcessWebhookEventOptions{
			Body:      body,
			Signature: "v1=" + strings.Repeat("0", 64) + ", " + SignProcessWebhookEvent(body, testWebhookSecret),
			Secret:    testWebhookSecret,
		})
		require.NoError(t, err)
	})

	t.Run("RejectsTampered", func(t *testing.T) {
		original := webhookBody(t, nil)
		signature := SignProcessWebhookEvent(original, testWebhookSecret)
		flipped := signature[:len(signature)-1] + "0"
		if strings.HasSuffix(signature, "0") {
			flipped = signature[:len(signature)-1] + "1"
		}
		for name, tc := range map[string]struct {
			body      []byte
			signature string
			secret    string
		}{
			"Body":        {bytes.Replace(original, []byte(`"exitCode":3`), []byte(`"exitCode":0`), 1), signature, testWebhookSecret},
			"Signature":   {original, flipped, testWebhookSecret},
			"NoScheme":    {original, strings.TrimPrefix(signature, "v1="), testWebhookSecret},
			"Missing":     {original, "", testWebhookSecret},
			"WrongSecret": {original, SignProcessWebhookEvent(original, strings.Repeat("t", 32)), testWebhookSecret},
			"EmptySecret": {original, SignProcessWebhookEvent(original, ""), ""},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := VerifyProcessWebhookEvent(VerifyProcessWebhookEventOptions{
					Body: tc.body, Signature: tc.signature, Secret: tc.secret,
				})
				webhookErr := require.ErrorAs[*WebhookError](t, err)
				require.Contains(t, webhookErr.Error(), "signature")
			})
		}
	})

	t.Run("RejectsStaleOrFutureTimestamp", func(t *testing.T) {
		for _, offset := range []time.Duration{-10 * time.Minute, 10 * time.Minute} {
			body := webhookBody(t, map[string]any{"timestamp": time.Now().Add(offset).Unix()})
			_, err := verifySigned(body, 0)
			webhookErr := require.ErrorAs[*WebhookError](t, err)
			require.Contains(t, webhookErr.Error(), "timestamp")
			// A wider window, or none, accepts it.
			_, err = verifySigned(body, 15*time.Minute)
			require.NoError(t, err)
			_, err = verifySigned(body, -1)
			require.NoError(t, err)
		}
	})

	t.Run("RejectsSignedBodyWithoutTimestamp", func(t *testing.T) {
		for name, body := range map[string][]byte{
			"NotJSON":    []byte("not json"),
			"Array":      []byte("[]"),
			"Missing":    webhookBody(t, map[string]any{"timestamp": nil}),
			"String":     webhookBody(t, map[string]any{"timestamp": "1800000000"}),
			"Bool":       webhookBody(t, map[string]any{"timestamp": true}),
			"Fractional": webhookBody(t, map[string]any{"timestamp": 1.5}),
		} {
			t.Run(name, func(t *testing.T) {
				_, err := verifySigned(body, 0)
				webhookErr := require.ErrorAs[*WebhookError](t, err)
				require.Contains(t, webhookErr.Error(), "timestamp")
			})
		}
	})

	t.Run("ChecksAgeBeforeParsing", func(t *testing.T) {
		// Too old and malformed: the age check answers first, so a replayed
		// body is never parsed.
		body := webhookBody(t, map[string]any{"timestamp": time.Now().Add(-10 * time.Minute).Unix(), "exitCode": "x"})
		_, err := verifySigned(body, 0)
		webhookErr := require.ErrorAs[*WebhookError](t, err)
		require.Contains(t, webhookErr.Error(), "timestamp")
	})

	t.Run("RejectsSignedBodyThatIsNotAValidEvent", func(t *testing.T) {
		for name, body := range map[string][]byte{
			"Array":             []byte("[]"),
			"StringExitCode":    webhookBody(t, map[string]any{"exitCode": "x"}),
			"FractionalExit":    webhookBody(t, map[string]any{"exitCode": 3.7}),
			"BoolExitCode":      webhookBody(t, map[string]any{"exitCode": true}),
			"ObjectSandbox":     webhookBody(t, map[string]any{"sandbox": map[string]any{"name": "x"}}),
			"NumericPID":        webhookBody(t, map[string]any{"pid": 42}),
			"NumericCompletion": webhookBody(t, map[string]any{"completedAt": 1}),
			"StringTimestamp":   webhookBody(t, map[string]any{"timestamp": "1800000000"}),
			"MissingExitCode":   webhookBody(t, map[string]any{"exitCode": nil}),
			"MissingCompletion": webhookBody(t, map[string]any{"completedAt": nil}),
			"NullExitCode":      bytes.Replace(webhookBody(t, nil), []byte(`"exitCode":3`), []byte(`"exitCode":null`), 1),
			"NullPID":           bytes.Replace(webhookBody(t, nil), []byte(`"pid":"42"`), []byte(`"pid":null`), 1),
			"OnlyType":          []byte(`{"type":"process.exited"}`),
			"NoType":            []byte(`{"timestamp":1}`),
		} {
			t.Run(name, func(t *testing.T) {
				_, err := verifySigned(body, -1)
				require.ErrorAs[*WebhookError](t, err)
			})
		}
	})
}

func requireSameJSON(t *testing.T, expected, actual []byte) {
	t.Helper()
	var want, got any
	require.NoError(t, json.Unmarshal(expected, &want))
	require.NoError(t, json.Unmarshal(actual, &got))
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	require.Equal(t, string(wantJSON), string(gotJSON))
}
