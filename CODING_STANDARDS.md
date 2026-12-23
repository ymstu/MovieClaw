# Coding Standards (Review Checklist)

Judgment-call rules for reviewers. Mechanical rules are enforced by linters and CI (`.github/workflows/go.yml`, `server/Makefile`) and are not duplicated here.

## Async and streaming tests

- SSE, outbox, queue, and polling flows must be tested by explicitly triggering the producer wake/drain path (`pushWakeOutbox`, `Flush`, or the flow's equivalent). Tests must not rely on a production poll interval racing a shorter or equal test deadline.
- When reviewing an async test, check that every enqueue/insert has a matching wake or deterministic flush before the test waits, and that the wait deadline has a wide margin over expected delivery.
- Streaming tests must cancel or close the stream and assert the handler exits, so leaked goroutines fail the test.
