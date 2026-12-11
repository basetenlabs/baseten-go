# Contributing

## Contribution policy

We only accept contributions from users of the Baseten Go SDK (in practice, Baseten users) whose changes come from their own use of the project. Given the cost of review and maintenance, we don't accept unsolicited contributions from non-users, such as changes found by scanning the codebase with AI or other tools. We may ask how you use the Baseten Go SDK and close pull requests that don't meet this policy.

Report security issues through our [vulnerability disclosure policy](https://www.baseten.co/security/vdp/), not GitHub issues or pull requests.

## Regenerating API Clients

Generated code lives in `client/managementapi/`, `client/inferenceapi/`, and `client/sandboxapi/`. To regenerate from the checked-in OpenAPI specs:

```sh
cd internal/tools/apigen && go run .
```

To download the latest specs from Baseten before regenerating:

```sh
cd internal/tools/apigen && go run . -update-specs
```

## End-to-End Tests

E2e tests in `client/e2e_test.go` run against a live Baseten environment. They are skipped automatically when `BASETEN_E2E_TEST_API_KEY` is not set.

To bootstrap the test model, see [baseten-python](https://github.com/basetenlabs/baseten-python)'s contributing guide.

### Running

```bash
BASETEN_E2E_TEST_API_KEY=... \
BASETEN_E2E_TEST_DOMAIN=... \
BASETEN_E2E_TEST_MODEL_ID=... \
    go test ./...
```
