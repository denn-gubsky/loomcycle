---
name: Channel/unlisten
description: "Channel op=unlisten — stop the runtime reading a channel for this run."
---
`unlisten` stops the runtime reading a channel this run listens to. A batch
already on its way into the run still arrives.

## Arguments

- `channel` (required) — the channel as you named it to `listen`.

## Returns

`{channel, listening: false, was_listening}`. `was_listening` is false when the
run did not listen to the channel.

## Examples

```json
{"op": "unlisten", "channel": "app/events"}
```

```json result
{"channel": "app/events", "listening": false, "was_listening": true}
```
