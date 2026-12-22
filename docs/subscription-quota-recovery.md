# Subscription quota recovery

Claude, Codex, and GitHub Copilot OAuth accounts with active quota cooldowns are
rechecked even when the dashboard is closed. The service reads the provider's
usage endpoint; it never redeems a reset or sends an inference request. Healthy
accounts, API keys, custom upstreams, disabled accounts, and accounts requiring
sign-in are excluded. Each uncooled subscription is probed once after startup or a
new sign-in, when its models are registered, so a seat that is already out of
quota is cooled before receiving traffic. Token renewal does not repeat the
probe. Home continues to own its own routing state.

A reading that shows a limit fully used cools the seat until the reset time the
provider reports. A model-scoped limit, such as Fable's weekly one, cools only
that model family. Readings never shorten a cooldown, and these are not treated
as exhausted: a limit without a credible reset time, a Claude account with paid
extra usage left, a Codex plan the provider still allows, and a separate Codex
SIWC grant. A later healthy reading releases the cooldown, including one restored
from disk by `save-cooldown-status`, which is rechecked right after startup.

An explicit GitHub `chat_enabled: false` excludes the Copilot seat from routing,
including session affinity, even when quota is available. The hub persists that
observation for the GitHub grant and rechecks it. An explicit `true` restores
entitlement. An omitted field preserves the last observation.

The first read is eligible one minute after the last state update, checked every
30 seconds. Subsequent reads are at least five minutes apart. Two workers limit
concurrency. Failures increase the interval up to 30 minutes, and an upstream
Retry-After can delay it further. Shutdown cancels the reads.

When a Claude or Codex usage read fails with HTTP 401 (for example after an
in-place subscription upgrade invalidates the previous access token before its
scheduled expiry), the hub refreshes the OAuth credential once while fencing on
its registration epoch and credential version, then retries the usage read once
with the rotated token before reconciling routing cooldowns. Copilot usage reads
use the GitHub OAuth `refresh_token` directly and do not trigger inference token
refresh on 401. An explicit v8 single-credential refresh
(`POST /v8/management/credentials/refresh`) on a quota-cooled account also
performs a best-effort usage read and reconciles routing immediately when
capacity is available.

Successful quota reads release only quota blocks for which the returned usage
proves capacity is available. Unknown, malformed, stale, or exhausted windows
preserve the cooldown. A snapshot from before another rejection, credential
replacement, or disable operation cannot clear the newer state. Independent
model failures, authentication failures, and forced cooldowns remain intact.
Routing, model registry projections, and persisted cooldowns update together.

The v8 dashboard reads quota for a single credential with
`POST /v8/management/credentials/quota` and `{"auth_index":"<credential index>"}`.
The response contains `provider`, `auth_index`, `observed_at` (when the provider
was read), `quota` and `stale`. Claude adds `reset_grants`: the raw `cedar_ember`
block, or null. The hub never claims a reset itself.

Dashboards, the monitor and usage reads made through `/requests/api-call` share
one reading per credential. Simultaneous callers join one provider request, and
a reading is reused for two minutes. `"refresh": true` asks for a new one, at most
every 30 seconds and never before `retry_at`. When a read fails, the previous
reading of the same sign-in is returned with `stale: true`, `upstream_status` (0
when the provider did not answer) and `retry_at`. An api-call gets the provider's
failure status and a `Retry-After` header instead, so recorders never store an old
number as a new sample. Token renewal keeps the reading; a new sign-in or a
claimed reset drops it.

The hub keeps tokens server-side and returns only the fields used to display
quota. Claude, Codex and Copilot observations also reconcile local routing.
Antigravity reads the selected credential's Google project and returns
`summaries`, optional subscription tiers and, when available, `server_time`.
Google quota alone does not change routing or verify inference.

The endpoint returns 409 for a replaced credential or a Home-owned pool. A
Google verification challenge returns 403 with `error: "verification_required"`
and an optional Google Accounts URL. A credential that needs a new sign-in returns
400 with `error: "sign_in_required"` and `sign_in_required_since`. Other provider
errors without a previous reading return 502 with `error: "quota_read_failed"`,
`retry_at` and, when the provider answered, `upstream_status`. No upstream error
body is returned.

To request recovery without a display payload, use

```http
POST /v8/management/routing/cooldown/refresh
Content-Type: application/json

{"auth_index":"<credential index>"}
```

The response contains `status`, `auth_index`, and `recovered`. A successful read
with `recovered: false` does not imply that all limits have been restored.
This differs from `/routing/cooldown/reset`, which is the existing unconditional
administrative clear.

When a reset claimed through `/requests/api-call` is confirmed by the provider, the
hub drops the shared reading and releases the cooldowns that reset covers. This
does not depend on a usage read, which the provider often rate-limits just then.
Readings taken before the claim are discarded, and an exhausted reading in the
next two minutes cannot cool the seat again; a real rejection still can. If the
outcome is unknown or refused, only the reading is dropped.

After redeeming an exact Anthropic grant, the dashboard uses this authoritative
read instead of unconditionally clearing all routing blocks. Fable grants refill
Fable usage and return its consumed share to the all-model weekly allowance.
For example, if Fable has consumed its entire 50% allocation, that refund can
make 50% of the weekly all-model allowance available to Opus. Usage by other
models remains charged. No local percentage subtraction predicts the refund;
the provider's post-reset usage decides routing eligibility.

Regression tests use synthetic provider responses and simulated claims. They do
not redeem real subscription resets.

## Review notes and limits

Recovery fences quota rejections separately from ordinary request completions.
Successful traffic on another model does not invalidate the usage read. Token
reloads preserve the process-owned rejection revision. Dollar-denominated
`iguana_necktie` balances cannot prove Fable capacity; a scoped Fable observation
is required in that case. Versioned names such as `Fable 5.2` remain model-scoped.
Zero usage can recover without a reset timestamp; missing utilization remains
unknown and does not authorize recovery.

In Home mode, the refresh endpoint acknowledges `managed_by: "home"` with
`recovered: false`. It does not alter Home-owned routing state or turn an already
confirmed provider reset into a dashboard failure.

Shared usage reads end after 60 seconds, the bound management api-calls already
had, because one stalled read would otherwise block every caller of that
credential. `AGENTS.md` lists it with that exception.
