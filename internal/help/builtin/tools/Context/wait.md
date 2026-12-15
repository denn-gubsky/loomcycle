---
name: Context/wait
description: "Context op=wait — wait up to ms milliseconds in one call for something outside loomcycle (a CI job, a deploy), ended early by a pause or a message to this run."
---
`wait` blocks this one call, then answers. Use it between checks on something
**outside** loomcycle — a CI job, a deploy, a slow external service — instead
of calling a cheap tool in a loop: every extra call is a full model call with
your whole context.

Do not use it for things loomcycle can tell you about. For your own background
children use `Agent` `poll`; for a message use `Channel` `subscribe` or
`await`. Those end as soon as the thing happens, and `wait` cannot know that
it did.

Your run keeps its concurrency slot while it waits.

## Arguments

- `ms` — required, more than 0: how long to wait, in milliseconds. The operator
  sets a cap (60000 unless changed); a longer `ms` is cut to the cap and the
  answer carries `clamped_to_ms`. To wait longer, check and wait again.
- `reason` — optional, at most 200 characters: what you are waiting for. It is
  kept in the answer.

## Returns

`{waited_ms, ended_by, now, clamped_to_ms?, reason?}`. `now` is the time in the
form `time` gives as `now_rfc3339`. `ended_by` is:

- `time` — the wait ran its length. Check the thing you are waiting for.
- `steer` — input arrived for this run: a message from the operator, a
  delivery from a channel it listens to, or a request to compact its context.
  It takes effect at your next step; read what it brought before you wait again.
- `pause` — the runtime is being paused. Your run stops at its next step and
  goes on when the runtime resumes; wait again then if you still need to.

## Errors

- `wait_disabled` — the operator turned this operation off.
- `ms` missing or not more than 0, or `reason` too long.
- Outside an agent run (over MCP) the operation is refused.
- If the server stops while you wait, the call gets the error any interrupted
  call gets, not an `ended_by`. Nothing was lost: check, and wait again if you
  still need to.

## Examples

Wait half a minute for a build, then check it:

```json
{"op": "wait", "ms": 30000, "reason": "CI on the release branch"}
```

```json result
{"waited_ms": 30001, "ended_by": "time", "now": "2026-09-24T14:05:31.204118Z",
 "reason": "CI on the release branch"}
```
