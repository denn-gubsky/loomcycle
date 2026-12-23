# Reading and picturing the page

[FluidUI](../FLUIDUI.md)

## Reading the page: `Surface op=state`

Bound inputs stay on the page as the person types; the page posts them to the core (`./_fluid/state`), which checks each key is the bind key of an input in the tree holding a value that input could send, and keeps the latest on the `state` channel (one message, replaced; never listened to, never delivered). `Surface op=state` reads it:

```json
{"workspace": "game", "rev": 7, "shown_rev": 7, "local": {"guess": "a narwhal"}, "host": {"color_scheme": "dark", "locale": "uk-UA", "width": 390, "height": 720, "reduced_motion": false, "visible": true}}
```

`last_error`, when the page reported one for this surface, is `{rev, at, message}`, the message fenced as untrusted: it is built from your tree and the person's browser.

`rev` is the stored tree's revision; `shown_rev` is the stored tree's revision at the moment the page last posted its state (null until its first post, and it can lag behind `rev`); `local` is the bound values; `host` is the person's device as the client told the page: `color_scheme` (`light` or `dark`), `locale` (a BCP 47 tag), `width` and `height` (px), `reduced_motion` and `visible`, each present once the client has said it (see [The host channel](host-channel.md#the-host-channel-host-tokens-rfc-hm-p3)).

The page posts each half when it changes, and the core merges a post into the stored state: a half the post leaves out is kept. A host-only post (the client's context changed, with no gesture) keeps the person's stored `local`, and a local-only post keeps the stored `host`. Of the stored `local`, only keys the tree still binds, holding a value their input could send, are kept, so a screen you replaced never blocks a later post. The stored state carries over only from the same person: a state another principal posted is never republished as this person's, and the post then stands alone. Two posts at once may both read the same stored state; the later one wins, losing at most the other's half until its next post. Read `state` when you need what the person typed without making every keystroke an event: keep free text in `bind`, and give the form or a button the event that wakes you.

## A picture of the surface: `Surface op=snapshot` (RFC IE)

`Surface op=snapshot` draws the surface as it is stored (its tree, data and design), or a tree the call gives, in a headless browser and returns the picture to the agent, with a short list of what the page noticed about its own drawing. Nothing of the surface changes, and nothing is published.

```json
{"op": "snapshot", "workspace": "game", "width": 390, "height": 844, "scale": 2, "theme": "dark"}
```

```json
{"workspace": "game", "rev": 7, "data_rev": 3, "design_rev": 2, "theme": "dark", "width": 390, "height": 844, "scale": 2,
 "bytes": 184223, "sha256": "…", "media_type": "image/png",
 "notices": [{"node": "price", "kind": "text_clipped"}, {"node": "hero", "kind": "image_failed"}], "notices_truncated": false}
```

- **Arguments.** `width` and `height` set the viewport in CSS pixels: at most 1920 by 1080, default 1280 by 800. `scale` is the device pixel ratio, 1 or 2. `full_height` draws the whole page, up to the operator's `max_height_px`. `theme` draws in one of the design's themes without changing the surface. `color_scheme` (`light`, the default, or `dark`) is what an `auto` theme follows. `locale` is the host locale to draw with: by default the person's last, else `en`. `to_model: false` returns no picture, only its size, hash and notices.
- **Notices.** At most 50, each `{node, kind}`:
  - `text_clipped`: a text's content is cut by its box.
  - `overflow_x`: a node is wider than the viewport.
  - `image_failed`: a picture did not load.
  - `media_poster_missing`: a `video` has no `poster`, so the picture shows only its label.
  - `empty`: a node bound to data drew nothing.
  - `skipped`: a node a snapshot does not draw.
  - `below_fold`: without `full_height`, the first node under the viewport.
  - `effects_skipped`: a step tapped something with [`effects`](effects.md), which a snapshot does not play.
  
  `errors`, when the page threw, comes fenced as untrusted text.
- **Steps on the page (`actions`).** Up to 20 steps, taken as a person's gestures before the picture: `{tap: node}` (a `tabs`' panel is tapped on its tab, a `section` on its title row, a `dialog` on its close button), `{tap: {node, key, action}}` (a `list` item's action) and `{tap: {node, value}}` (a `rating`'s star or half star of that value), `{type: {node, text}}` (on a `date_input`, `text` is a value it may send, typed part by part in the order the browser draws the field; press Tab after it, or wait a second, to send the change), `{clear: node}`, `{select: {node, value}}` (an option of a `choices` node: on a `dropdown` its picker is opened and the option clicked, in a `multiple` one with the platform's toggle key, which adds the option or takes it out; on a selectable `table`, the value is a row's key and its select control is clicked wherever the page's sort put it), `{key: Enter|Tab|Escape|Space|arrow}`, `{wait_ms: n}` (at most 2000), and `{shot: true}` for a picture mid-way (at most 4). The result adds `actions` (each step's `ok`, or why not: `not_found`, `hidden`, `disabled`, `covered`, `skipped`, `not_a_field`), `events` (what the page would have sent, each with its step, the runtime's `check` of it (`ok`, `stale: …` for an event the runtime would drop quietly as stale, or why it would refuse it), and `then: applied_locally` when a prepared reaction drew), `state` (the person's input as last reported), and `step_pictures`. A failed step stops the list; the final picture is still taken. Nothing is published: no run hears the events, and the stored tree does not change.
- **A tree given as data.** With `tree` (and optional `data` and `design`), the snapshot draws that instead of the surface as stored, checked as `render`, `data` and `design` check them. Nothing of it is stored, the workspace need show no surface, and the result's `rev` is 0 with no `data_rev` or `design_rev`: a way to try a screen before showing it.
- **Storing the picture.** `store: {document: {scope, chunk_id}}` also writes the final, full-size picture as that chunk's image asset, through the run's own `Document op=set_asset` and its hooks: the Document grant, the scope, the chunk's rules and the asset cap apply. The result carries `stored {scope, chunk_id, revision}`, or `store_error {code, message}` with the picture still returned.
- **What it does not draw.** A custom component is a labelled placeholder, reported `skipped`: no code of the agent's runs in a snapshot. A map draws its markers on a plain ground, since no tile is fetched. Feeds are not polled, so the data model is drawn as last stored. The person's own typing in a live page (`local`) is not applied.
- **How it is drawn.** The core freezes the surface into a bundle: the shell's files, the state as data in the page, the bundled fonts, the tenant font faces its design pins (see [A tenant's own fonts](design-systems.md#a-tenants-own-fonts)), and the pictures the tree shows, read by the same rules as `./_fluid/files/`. The bundle is at most 8 MiB; a picture that does not fit is noticed `image_failed`. The workspace's worker runs the snapshot driver in the workspace's browser session. The driver drives Chromium over its DevTools pipe and answers every request the page makes from the bundle, or fails it; the page's posts are answered as the intake would answer them, and recorded. No port is opened, and the browser reaches no address, the session's own loopback included.
- **What it needs.** The operator's `workspace.surface.snapshot.enabled`, and a `container`-engine worker whose session image carries the browser and the snapshot driver (the `surface-snapshot` label); otherwise it is refused `snapshot_off` or `browser_unavailable`. One shot at a time per workspace, shared with `Workspace op=screenshot` (`busy`). At most 45 s (`timeout`). At most `max_per_minute` a run (`rate_limited`). The picture is scaled for the model as `view`'s is, and refused for a model that cannot see images; `to_model: false` works with any model.
