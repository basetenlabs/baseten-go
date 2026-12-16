package sandbox_test

import (
	"io"
	"log"
	"net/http"
	"os"

	"github.com/basetenlabs/baseten-go/sandbox"
)

// A process started with a CallbackURL and CallbackSecret reports its exit
// to that URL, instead of being polled. The receiver checks the signature on
// the raw body before acting on the event.
func ExampleVerifyProcessWebhookEvent() {
	secret := os.Getenv("PROCESS_CALLBACK_SECRET")
	http.HandleFunc("/hooks/process", func(w http.ResponseWriter, r *http.Request) {
		// Bounded, since the body is read before its signature is checked.
		// A process webhook is well under 1 MiB.
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "unreadable or oversized body", http.StatusBadRequest)
			return
		}
		event, err := sandbox.VerifyProcessWebhookEvent(sandbox.VerifyProcessWebhookEventOptions{
			Body:      body,
			Signature: r.Header.Get(sandbox.WebhookSignatureHeader),
			Secret:    secret,
		})
		if err != nil {
			http.Error(w, "invalid webhook", http.StatusUnauthorized)
			return
		}
		// Event types this SDK does not know yet are acknowledged and
		// skipped.
		if kind, _ := event.Discriminator(); kind == "process.exited" {
			exited, err := event.AsProcessExitedEvent()
			if err != nil {
				http.Error(w, "invalid webhook", http.StatusBadRequest)
				return
			}
			log.Printf("process %s exited with code %d", exited.Name, exited.ExitCode)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	log.Fatal(http.ListenAndServe(":8080", nil))
}
