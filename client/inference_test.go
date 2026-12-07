package client_test

import (
	"strings"
	"testing"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/internal/require"
)

func TestNewInferenceClient(t *testing.T) {
	t.Run("RequiresAPIKey", func(t *testing.T) {
		_, err := client.NewInferenceClient(client.InferenceClientOptions{ModelID: "abc"})
		require.Error(t, err)
	})

	t.Run("RequiresModelOrChainOrBaseURL", func(t *testing.T) {
		_, err := client.NewInferenceClient(client.InferenceClientOptions{APIKey: "test-key"})
		require.Error(t, err)
	})

	t.Run("BaseURLMutuallyExclusiveWithModelID", func(t *testing.T) {
		_, err := client.NewInferenceClient(client.InferenceClientOptions{
			APIKey:  "test-key",
			BaseURL: "https://custom.example.com",
			ModelID: "abc",
		})
		require.Error(t, err)
	})

	t.Run("BaseURL", func(t *testing.T) {
		c, err := client.NewInferenceClient(client.InferenceClientOptions{
			APIKey:  "test-key",
			BaseURL: "https://custom.example.com",
		})
		require.NoError(t, err)
		require.NotNil(t, c.API())
	})

	t.Run("MutuallyExclusive", func(t *testing.T) {
		_, err := client.NewInferenceClient(client.InferenceClientOptions{
			APIKey:  "test-key",
			ModelID: "abc",
			ChainID: "def",
		})
		require.Error(t, err)
	})

	t.Run("RejectsValuesThatCouldChangeTheHost", func(t *testing.T) {
		values := []string{
			"x.attacker.example/..",
			"x.attacker.example?",
			"x.attacker.example#",
			"x@attacker.example",
			"x:443/..",
			`x.attacker.example\`,
			"a.b",
			"abc\n",
			" abc",
			"-abc",
			"abc-",
		}
		for _, value := range values {
			for name, opts := range map[string]client.InferenceClientOptions{
				"model ID":    {APIKey: "test-key", ModelID: value},
				"chain ID":    {APIKey: "test-key", ChainID: value},
				"environment": {APIKey: "test-key", ModelID: "abc123", Environment: value},
			} {
				_, err := client.NewInferenceClient(opts)
				if err == nil {
					t.Errorf("%s %q: expected an error", name, value)
				} else if !strings.Contains(err.Error(), name+" must contain only") {
					t.Errorf("%s %q: unexpected error: %v", name, value, err)
				}
			}
			if _, err := client.InferenceClientHost(value, "", "", ""); err == nil {
				t.Errorf("InferenceClientHost model ID %q: expected an error", value)
			}
			if value == "a.b" {
				// A host name, so valid as a root API host.
				continue
			}
			if _, err := client.InferenceClientHost("abc123", "", "", value); err == nil {
				t.Errorf("InferenceClientHost root API host %q: expected an error", value)
			} else if !strings.Contains(err.Error(), "root API host must be a host name") {
				t.Errorf("InferenceClientHost root API host %q: unexpected error: %v", value, err)
			}
		}
	})

	t.Run("AcceptsLettersDigitsAndInnerHyphens", func(t *testing.T) {
		host, err := client.InferenceClientHost("Abc123", "", "prod-us-2", "")
		require.NoError(t, err)
		require.Equal(t, "model-Abc123-prod-us-2.api.baseten.co", host)
	})

	t.Run("RootAPIHost", func(t *testing.T) {
		for _, root := range []string{"api.staging.baseten.co", "localhost", "localhost:8443"} {
			host, err := client.InferenceClientHost("abc123", "", "", root)
			require.NoError(t, err)
			require.Equal(t, "model-abc123."+root, host)
		}
	})

	t.Run("RejectsAHostLabelThatIsTooLong", func(t *testing.T) {
		fits := strings.Repeat("a", 63-len("model-"))
		host, err := client.InferenceClientHost(fits, "", "", "")
		require.NoError(t, err)
		require.Equal(t, "model-"+fits+".api.baseten.co", host)

		_, err = client.InferenceClientHost(fits+"a", "", "", "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "longer than 63")

		_, err = client.InferenceClientHost("abc", "", strings.Repeat("e", 54), "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "longer than 63")
	})

	t.Run("ModelWithoutEnvironment", func(t *testing.T) {
		c, err := client.NewInferenceClient(client.InferenceClientOptions{
			APIKey:  "test-key",
			ModelID: "abc123",
		})
		require.NoError(t, err)
		require.NotNil(t, c.API())
	})

	t.Run("ModelWithEnvironment", func(t *testing.T) {
		c, err := client.NewInferenceClient(client.InferenceClientOptions{
			APIKey:      "test-key",
			ModelID:     "abc123",
			Environment: "prod-us",
		})
		require.NoError(t, err)
		require.NotNil(t, c.API())
	})

	t.Run("ChainWithoutEnvironment", func(t *testing.T) {
		c, err := client.NewInferenceClient(client.InferenceClientOptions{
			APIKey:  "test-key",
			ChainID: "def456",
		})
		require.NoError(t, err)
		require.NotNil(t, c.API())
	})

	t.Run("DeferAuthSucceedsWithoutAPIKey", func(t *testing.T) {
		c, err := client.NewInferenceClient(client.InferenceClientOptions{
			DeferAuth: true,
			ModelID:   "abc123",
		})
		require.NoError(t, err)
		require.NotNil(t, c.API())
	})

	t.Run("DeferAuthRejectsAPIKey", func(t *testing.T) {
		_, err := client.NewInferenceClient(client.InferenceClientOptions{
			APIKey:    "test-key",
			DeferAuth: true,
			ModelID:   "abc123",
		})
		require.Error(t, err)
	})
}
