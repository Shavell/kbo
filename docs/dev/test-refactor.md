# Test refactor of the plugin and the gateway

December 2026, on top of v0.6.0. Two scopes: the KubeBench plugin
(TypeScript, no tests before) and the Go package `internal/gateway`.
Method: one example per test, comparing whole values; decisions pulled
into pure functions and tested where they are made; slow tests only for
what only they can prove, each removal proven by breaking the code; and
the cost of every test measured against a budget (5 ms for a pure
function, 100 ms for a route, 50 ms for a service on a real store).

## KubeBench plugin

**Refactor (behaviour unchanged).** The decisions of the dialogs and tabs
moved into three modules without React, each with its own test file:

- `forms.ts`: names, namespace lists and patterns, applications, the
  Backup and Restore objects of the forms, and the new
  `datastoreByDefault`, `ttlHours` and `mappingProblems` (before inline in
  the dialogs).
- `status.ts`: `restorable`, `newestFirst` (two copies merged),
  `storageBlock` (the same decision in the list and the backup form),
  `volumesProgress`, `partsOf`, `copyText`, `copySortKey`,
  `volumeMessage`, `hookMessage`.
- `format.ts`: `formatBytes` and `formatTime` (two copies merged) with the
  language, and for times the time zone, as arguments that default to
  the page's.

The unused `stored()` was removed. Vitest runs the tests (`npm test`, also
in CI's plugin job); no browser or component tests were added.

**Cases.** 136 table tests: every branch, both sides of every bound
(48/49-character name bases, 63/64-character names and namespaces,
53/54-character release names, 253/254-character workload names), empty
and full input, and values at a type's edge (zero and negative sizes,
the largest unit, names outside ASCII, sizes and times in English,
German and Turkish, another time zone).

**Proof.** 22 single breaks of the code, one at a time: 21 made a test
fail. The one left, `validName` without its length check, is
equivalent: the pattern already refuses an empty name.

**Speed.** Before: no tests. After, median of four runs one file at a
time:

| Category | Total | Setup | Tests | Avg per test | Budget | Over budget |
|---|---|---|---|---|---|---|
| Pure functions | 106 ms | 83 ms | 136 | 0.2 ms | 5 ms | 0 |

The first run had two tests over budget, each paying a first use of ICU
in its worker: number formatting (9.6 ms) and string collation (5 ms),
measured inside Vitest. Both now happen in `beforeAll`. The slowest
file takes 40 ms (budget 100 ms); `npm test` uses 0.75 s of CPU.

## Go package internal/gateway
### Cause of the 0.5 s per test

net/http's `rstAvoidanceDelay`: `conn.closeWriteAndWait` sleeps 500 ms before closing a connection whose request body the handler did not read to the end (a refused, busy or broken-off PUT). `httptest.Server.Close` waits for that sleep. Measured: a refused PUT took 2 ms; `ts.Close()` then took 500.9 ms.

**Fix (harness only):** at the end of a test, wait until every request has been answered (an in-flight counter around the handler), then close the server in the background. No timeout was raised and no check was weakened.

**Other causes:** WaitReady waited out real timeouts (300 + 200 + 200 ms). The busy test used a 200 ms QueueTimeout, now 20 ms. httptest's RSA certificate cost a third of the package's CPU in handshakes; the test gateways now share one ECDSA P-256 certificate made once per run, as the operator's PKI issues them.

### Verdicts for the old tests

| Old test | Verdict | Covered by |
|---|---|---|
| TestClientConformsToTheStoreContract | stays (moved to client_test.go) | only the client and a real gateway prove the store contract |
| TestRequestsWithoutAValidTokenAreRefused | removed | TestVerify (garbage, another key, expired), TestBearerToken, the 401 subtest of every route, TestErrorOf (401 → ErrToken) |
| TestAWriteTokenStoresOnlyBelowItsPrefixAndCannotReadBack | removed | TestClaimsCovers, TestClaimsAllows, TestPutObject 200/403, write-token 403s of GET/HEAD/DELETE/tree/list |
| TestAReadTokenReadsOnlyBelowItsPrefixAndCannotChangeAnything | removed | TestClaimsAllows, TestClaimsAllowsStatus, TestGetObject/200, TestList/403, TestPutObject/403, TestDeleteObject/403 (read), TestStatus/403 |
| TestTheReaderKeySignsOnlyReadTokens | moves | TestVerifyWithReader; TestGatewayWithAReaderKey 200/401 |
| TestAnAdminTokenWithAPrefixCannotLeaveIt | removed | TestDeleteTree/403 (prefix below), TestStatus/403, TestClaimsAllowsStatus |
| TestPutWithAWrongChecksumStoresNothing | moves | TestPutObject/422, TestCheckChecksum, TestUploadBody |
| TestPutWithoutAChecksumStoresNothing | moves | TestPutObject/400 no trailer, TestCheckChecksum |
| TestPutThatBreaksOffStoresNothing | removed | TestClientPut/a source that fails, TestPutObject/no answer: a body that breaks off, TestUploadBody/breaks off, storetest FailedPutLeavesNoObject |
| TestInvalidKeysAreRefusedByTheServerItself | stays as TestDotSegmentsAreRefused | plus a 400 on every route; each 400 now asserts the storage was never asked |
| TestAReadOnlyGatewayRefusesChanges | stays as TestReadOnlyGateway | plus TestServerProbe/a read-only gateway |
| TestStatusReportsTheLastProbe | moves | TestReadyz, TestStatus/200, TestServerProbe, TestServerStatus, TestReadinessAt |
| TestStorageErrorsReachTheClientAsStoreErrors | moves down | TestErrorStatus, TestErrorOf, TestStoreErrorsCrossTheProtocol; route TestStorageDown, TestStorageErrors |
| TestAnUnreachableGatewayIsUnavailable | removed | TestClientPut/a stopped gateway, TestTransportError |
| TestWaitReadyWaitsForTheStorageOfARestartedGateway | moves | TestPollReady, TestClientWaitReady, TestClientReady |
| TestTheClientTrustsOnlyTheGivenCertificate | stays as TestClientTLS | plus TestNewClient |
| TestUploadsBeyondTheLimitAreRefusedAsBusy | stays as TestUploadLimit | QueueTimeout 20 ms |
| TestADownloadThatBreaksOffIsNotMistakenForAShortObject | stays as TestStorageBreaksOff | 64 KiB object, plus a log check |
| TestSignAndVerifyRoundTrip | removed | TestSign (exact token) + TestVerify (exact claims) |
| TestVerifyRefusesAnExpiredToken, …AnotherKey, …TamperedClaims, …MalformedTokens, …AShortKey | rewritten | subtests of TestVerify, one per branch and per edge |
| TestSignRefusesBadInput | rewritten | TestSign |
| TestClaimsScope | rewritten | TestClaimsCovers + TestClaimsAllows |
| TestVerifyWithReaderAcceptsOnlyReadTokensOfTheReaderKey | rewritten | TestVerifyWithReader |
| FuzzVerify, FuzzVerifyWithReader | stay, unchanged | |

**Proof:** with the old tests removed, the behaviour each one asserted was broken in the code 47 times, one break at a time; every break made a remaining test fail.

Four breaks at first left every test passing, and none of them would have failed the old tests either. Each now has a test:
- A read token deleting objects or trees: new 403 tests.
- The server skipping its own key check: the file store refused the key too. The 400 tests now assert that the storage was never asked.
- uploadBody turning a broken-off upload into a clean end: the file store's context check hid it. Now tested directly (TestUploadBody).
- An aborted download returning normally instead of panicking: net/http closes the connection anyway. The test now also checks the log.

### Cases added

- **Pure functions:** endpointOf, bearerToken, checkChecksum, errorStatus, errorOf and the round trip of both, readinessAt, baseURLOf, checkStored, objectOf, transportError, Sign (exact tokens, key-length edges), Verify (expiry ±1 s, every malformed branch), covers, Allows*, allowsStatus.
- **Routes:** every status once per route. That includes the ones that had no test: /healthz, 405s, HEAD, 204, tree 200/400, list 200 empty, unknown path 404, storage 502/500/503 on every route, an expired token, stale readiness after 3 probe intervals, IdleTimeout, a gateway without the reader key, and the log line of a request (subject, no token).
- **Services:** Probe (works, down, read-only, repeated result logs once, failure after success), Status (never probed, at and over three intervals), RunProbes (ended context, every interval), the client against a fake gateway that records what it receives (each method, refusal, wrong stored checksum, non-JSON answer, invalid key sends nothing, stopped gateway), pollReady, hashingBody, uploadBody, idleDeadline.

### Code refactors (behaviour unchanged)

- protocol.go: `endpointOf`, `bearerToken`, `checkChecksum`, `errorStatus` (server side) and `errorOf` (client side).
- token.go: `Claims.allowsStatus`.
- client.go: `baseURLOf`, `checkStored`, `pollReady`.
- readiness.go (new): RunProbes, Probe and Status moved here, plus the pure `readinessAt`.
- server.go: `idleDeadline.extendAt(now)`, and an unexported `now` clock on Server (`time.Now` by default).

### Bugs found (pinned, with a skipped test for the right behaviour)

All three are fixed since, with their tests turned on (see the
CHANGELOG); the MCP server had the same `Bearer` case bug and is fixed
too.

1. A client that stalls past IdleTimeout gets **500 internal**, carrying a TCP read error with addresses. `errorStatus` means stalled clients to get 408, but the deadline error is not `context.DeadlineExceeded`. Skipped test: `TestErrorStatusOfAStalledClient`.
2. `Verify` accepts a correctly signed token whose claims `Sign` refuses (an unknown access), against the rule FuzzVerify states. It cannot be exploited without the key. Skipped test: `TestVerifyAcceptsOnlyClaimsSignAccepts`.
3. The `Bearer` scheme is case-sensitive, but RFC 7235 makes auth schemes case-insensitive, so outside readers sending `bearer` are refused. Skipped test: `TestBearerTokenSchemeIsCaseInsensitive`.

**Notes, not bugs:**
- WaitReady's error wraps `context.DeadlineExceeded`, not `ErrUnavailable`, when its timeout ends during a request.
- The read-only check in `put()` changes nothing a client can see, because the `store.ReadOnly` wrapper refuses too.

### Speed

Package `internal/gateway`: medians of 3 `go test -count=1 -json` runs. A test is a leaf (subtest); Setup is a top-level test's own time outside its subtests (starting gateways).

**Before (main):**

| Category | Budget | Tests | Setup (ms) | Tests (ms) | Total (ms) | Avg (ms) | Over budget |
|---|---|---|---|---|---|---|---|
| Pure functions | 5 ms | 20 | 0.1 | 0.4 | 0.5 | 0.02 | 0 |
| Route handlers | 100 ms | 3 | 0.0 | 9.7 | 9.7 | 3.23 | 0 |
| Services/client (real gateway) | 50 ms | 32 | 0.2 | 6574.2 | 6574.3 | 205.44 | 12 |
| **All** | | 55 | 0.3 | 6584.3 | 6584.6 | 119.71 | 12 |

**After:**

| Category | Budget | Tests | Setup (ms) | Tests (ms) | Total (ms) | Avg (ms) | Over budget |
|---|---|---|---|---|---|---|---|
| Pure functions | 5 ms | 172 | 0.9 | 2.2 | 3.1 | 0.01 | 0 |
| Route handlers | 100 ms | 75 | 10.7 | 90.7 | 101.5 | 1.21 | 0 |
| Services/client (fakes) | 5 ms | 45 | 0.4 | 13.0 | 13.3 | 0.29 | 0 |
| Services/client (real store or gateway) | 50 ms | 31 | 0.7 | 73.3 | 74.0 | 2.36 | 0 |
| **All** | | 323 (+3 skipped) | 12.7 | 179.2 | 191.9 | 0.55 | 0 |

**Slowest ten, before (ms):** UploadsBeyondTheLimit 706, WaitReady 705, RequestsWithoutAValidToken 515, AWriteToken 511, TheReaderKey 509, AReadToken 507, Conformance/CancelledPut 506, PutThatBreaksOff 506, Conformance/FailedPutKeepsPrevious 504, AReadOnlyGateway 504.

**Slowest ten, after (ms):** IdleTimeout/500 23.1 (a 20 ms IdleTimeout by design), UploadLimit/503 22.7 (a 20 ms QueueTimeout by design), Conformance/PutOfALargeStream 18.4, Conformance/ConcurrentPuts 7.0, Conformance/ListReturnsOneLevel 4.8, Conformance/DeletePrefix 4.5, Conformance/CancelledPut 4.4, Conformance/FailedPut 3.6, Conformance/FailedPutKeepsPrevious 2.9, RunProbes/every interval 2.9.

**Package CPU (the test binary, user + sys):** 0.31 s → 0.25 s. Wall time: 6.58 s → 0.19 s.

**Whole suite (`/usr/bin/time -p go test -count=1 ./...`, user + sys, 3 runs):**
- Before: 21.90 / 21.72 / 21.95 s (median 21.90), wall 14.1 s, 398 top-level tests.
- After: 23.49 (machine loaded) / 21.98 / 22.24 s (median 22.24, +1.5 %, within noise and the +25 % limit), wall 14.1 s, 427 top-level tests.
- Suite wall time is set by internal/agent/etcd.

### Out of scope, left as they are

**Slow tests:**
- internal/agent/etcd: TestEtcdClientCertificateProblemsAreReported 6.0 s, TestEtcdSnapshotComesFromTheFirstUsableMember 4.0 s, TestEtcdSnapshotFailsWhenNoMemberCanBeUsed 2.0 s.
- internal/store/s3: TestAnUnreachableServerIsUnavailable 3.0 s.
- internal/artifact: TestOpenRefusesAFrameWithAHugeWindow 0.47 s.

**Duplicates and overlaps:**
- cmd/kbo `TestOpenGatewayWaitsUntilTheGatewayIsReady` (0.13 s) repeats the waiting that TestPollReady and TestClientWaitReady cover. Only its wiring of gatewayWait and gatewayPoll is its own.
- internal/controller `TestReaderTokensVerifyOnlyWithTheReaderKey` overlaps TestVerifyWithReader, but proves the controller's signing. Keep it.

**Not tested:**
- IdleTimeout on downloads (needs a client that stops reading with full TCP buffers).
- The default values of MaxUploads, QueueTimeout and IdleTimeout.

### Verification

All passed:
- `test -z "$(gofmt -l .)"`, `go vet ./...`, `go test -race ./...`, `make lint` (0 issues).
- Three shuffled runs of the package (seeds 1, 42, 20261210).
- Each of the 61 top-level tests alone (`-run '^Name$'`).

## Whole Go suite

`go test -count=1 ./...` on the same machine, user + sys:

- Before: 21.7–24.7 s over four runs, 398 top-level tests.
- After both changes: 22.2–23.7 s over three runs, 427 top-level tests,
  wall time unchanged at 14.1 s (set by `internal/agent/etcd`).
