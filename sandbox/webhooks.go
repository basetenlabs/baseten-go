package sandbox

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/basetenlabs/baseten-go/client/sandboxapi"
)

// WebhookSignatureHeader is the header holding a sandbox webhook's
// signature, as on Baseten async inference webhooks.
const WebhookSignatureHeader = "X-BASETEN-SIGNATURE"

const webhookSignatureScheme = "v1="

const defaultWebhookMaxAge = 5 * time.Minute

// VerifyProcessWebhookEventOptions are the options for
// [VerifyProcessWebhookEvent].
type VerifyProcessWebhookEventOptions struct {
	// Body is the request body exactly as received, before any JSON
	// parsing, since the signature covers its bytes. Required.
	Body []byte

	// Signature is the value of the [WebhookSignatureHeader] header, empty
	// when the request has none. Several comma-separated v1= signatures are
	// accepted if any one matches.
	Signature string

	// Secret is the CallbackSecret the process was started with. Required.
	Secret string

	// MaxAge rejects a webhook whose timestamp is further than this from
	// now, in either direction, so a captured request cannot be replayed
	// later. Zero uses 5 minutes. A negative value skips the check.
	MaxAge time.Duration
}

// VerifyProcessWebhookEvent checks a process webhook's signature and age,
// then parses it. In that order, so an unsigned or replayed body is never
// parsed.
//
// The event's Discriminator is its type, and ValueByDiscriminator returns
// the typed event, such as a [sandboxapi.ProcessExitedEvent]. An event type
// this version of the SDK does not know yet is returned as is, with an
// error from ValueByDiscriminator. The event marshals back to the JSON it
// came from.
//
// Any failure is a *[WebhookError]: answer the request with an error status
// and do not act on it.
func VerifyProcessWebhookEvent(opts VerifyProcessWebhookEventOptions) (*sandboxapi.ProcessWebhookEvent, error) {
	if !webhookSignatureMatches(opts.Body, opts.Signature, opts.Secret) {
		return nil, &WebhookError{Reason: "webhook signature does not match"}
	}
	maxAge := opts.MaxAge
	if maxAge == 0 {
		maxAge = defaultWebhookMaxAge
	}
	if maxAge > 0 {
		if err := checkWebhookAge(opts.Body, maxAge); err != nil {
			return nil, err
		}
	}
	var event sandboxapi.ProcessWebhookEvent
	kind, err := webhookEventType(opts.Body)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(opts.Body, &event); err != nil {
		return nil, &WebhookError{Reason: "webhook body is not JSON", Err: err}
	}
	value, err := event.ValueByDiscriminator()
	if err != nil {
		// Event types added after this SDK was generated still parse, as
		// the union keeps the raw body. The generated union reports them
		// with this message only; TestVerifyProcessWebhookEvent covers it.
		if strings.HasPrefix(err.Error(), "unknown discriminator value") {
			return &event, nil
		}
		return nil, &WebhookError{Reason: fmt.Sprintf("webhook is not a valid %s event", kind), Err: err}
	}
	// A JSON decode leaves a missing or null field at its zero value, so
	// the generated type's required fields are checked for separately.
	if missing := missingRequiredFields(opts.Body, value); len(missing) > 0 {
		return nil, &WebhookError{Reason: fmt.Sprintf("webhook is not a valid %s event: %s missing or null", kind, strings.Join(missing, ", "))}
	}
	return &event, nil
}

// SignProcessWebhookEvent returns the [WebhookSignatureHeader] value a
// sandbox sends with body, for tests of a webhook receiver.
func SignProcessWebhookEvent(body []byte, secret string) string {
	return webhookSignatureScheme + hexHMAC(body, secret)
}

func hexHMAC(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func webhookSignatureMatches(body []byte, signature, secret string) bool {
	if signature == "" || secret == "" {
		return false
	}
	expected := []byte(hexHMAC(body, secret))
	matched := false
	for candidate := range strings.SplitSeq(signature, ",") {
		hexSignature, ok := strings.CutPrefix(strings.TrimSpace(candidate), webhookSignatureScheme)
		if !ok {
			continue
		}
		// Every candidate is compared, in constant time, so timing reveals
		// neither which one matched nor how much of it.
		if hmac.Equal(expected, []byte(hexSignature)) {
			matched = true
		}
	}
	return matched
}

// checkWebhookAge reads only the signed timestamp every event carries, so an
// old or replayed webhook is rejected before it is parsed.
func checkWebhookAge(body []byte, maxAge time.Duration) error {
	var fields struct {
		Timestamp *json.RawMessage `json:"timestamp"`
	}
	var timestamp int64
	if json.Unmarshal(body, &fields) != nil || fields.Timestamp == nil ||
		json.Unmarshal(*fields.Timestamp, &timestamp) != nil {
		return &WebhookError{Reason: "webhook has no integer timestamp"}
	}
	age := time.Since(time.Unix(timestamp, 0)).Abs()
	if age > maxAge {
		return &WebhookError{Reason: fmt.Sprintf("webhook timestamp is %s from now, over the %s allowed",
			age.Truncate(time.Second), maxAge)}
	}
	return nil
}

func webhookEventType(body []byte) (string, error) {
	var fields struct {
		Type *string `json:"type"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", &WebhookError{Reason: "webhook body is not a JSON object", Err: err}
	}
	if fields.Type == nil || *fields.Type == "" {
		return "", &WebhookError{Reason: "webhook has no event type"}
	}
	return *fields.Type, nil
}

// missingRequiredFields returns the JSON names of value's required fields,
// those without omitempty, that body leaves out or sets to null. Null is
// accepted only for a pointer field, which is how a nullable property is
// generated, since a decode leaves any other field at its zero value.
func missingRequiredFields(body []byte, value any) []string {
	var present map[string]json.RawMessage
	if json.Unmarshal(body, &present) != nil {
		return []string{"every field"}
	}
	var missing []string
	for field := range reflect.TypeOf(value).Fields() {
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "" || name == "-" || strings.Contains(options, "omitempty") {
			continue
		}
		raw, ok := present[name]
		if !ok || (string(raw) == "null" && field.Type.Kind() != reflect.Pointer) {
			missing = append(missing, name)
		}
	}
	return missing
}
