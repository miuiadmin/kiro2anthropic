## What changed

<!-- One or two sentences. Link the issue it closes, if any. -->

## Why

<!-- The problem this solves. If it changes behavior, say what used to happen. -->

## Verification

<!-- Commands you actually ran, with the result. "Tests pass" alone is not enough. -->

```
$ make vet
$ make test
$ go test -race ./internal/... -count=1
```

If this touches the Anthropic surface (SSE ordering, `tool_use`, `thinking`,
`count_tokens`), state which client you exercised it with and what you saw.

## Checklist

- [ ] `make fmt` and `make vet` are clean
- [ ] `make test` passes locally
- [ ] No new third-party dependency (or: I explained why one is required)
- [ ] No container/Docker/K8s artifact added
- [ ] No credential, token, or local machine path in the diff
- [ ] Protocol changes stay compatible with the Anthropic Messages API
