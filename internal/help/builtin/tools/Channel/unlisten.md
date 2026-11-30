---
name: Channel/unlisten
description: "Channel op=unlisten — stop the runtime reading a channel for this run."
---
`unlisten` stops the runtime reading a channel this run listens to. A batch
already on its way into the run still arrives.

The run's place in the channel is kept. If it listens to the channel again,
`from: oldest` goes on from that place instead of the channel's start, and
`from: now` skips what was published in between.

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
