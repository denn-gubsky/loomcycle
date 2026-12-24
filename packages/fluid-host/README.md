# @loomcycle/fluid-host

Embed a [loomcycle](https://github.com/denn-gubsky/loomcycle) FluidUI surface in your own React app.

A surface is a page an agent draws for a person, and, when shared, for other people of the same tenant. loomcycle serves it; a client shows it in a frame and tells it a few things about where it is shown. `SurfaceFrame` is that client half:

- it mints the frame path for the page and holds the page's lease while mounted;
- it draws the page in `<iframe sandbox="allow-scripts">`, never with `allow-same-origin`, and with `allow="fullscreen; picture-in-picture"` for the page's videos;
- it speaks the `fluidHost: 1` protocol: after the page's `ready` it sends the `context` (colour scheme, locale, size, reduced motion, your design tokens) and sends it again, whole, when a field changes; it sends `visibility` when the frame goes on or off screen;
- from the page it takes `ready`, `size`, `title` and `attention`, and nothing else.

The protocol is in loomcycle's FluidUI guide, "The host channel, `$host`, tokens" and "Security model".

## Install

```bash
npm install @loomcycle/fluid-host @loomcycle/client react react-dom
```

`@loomcycle/client` 1.174.0 or later, React 18 or 19. The package has no stylesheet and shows no text of its own.

## Use

```tsx
import { LoomcycleClient, type StreamEvent } from "@loomcycle/client";
import { SurfaceFrame } from "@loomcycle/fluid-host";

const baseUrl = "https://loomcycle.example.com";
const client = new LoomcycleClient({ baseUrl, authToken: userToken });

// A run's stream announces a page with a `surface` event; `fluid: 1` marks a
// FluidUI surface. Keep its payload and hand it to the frame.
function onEvent(ev: StreamEvent) {
  if (ev.type === "surface" && ev.surface?.fluid === 1) setSurface(ev.surface);
}

<SurfaceFrame
  client={client}
  baseUrl={baseUrl}
  surface={surface} // or exposureId="…"
  colorScheme="dark"
  locale="en-GB"
  tokens={{ accent: "#0b6e4f", bg: "#101418", fg: "#e8eaed", radius: "8px" }}
  height="auto"
  maxHeight={900}
  onTitle={(title) => setCardTitle(title)}
  onAttention={() => markUnread()}
  onError={(err, stage) => report(stage, err)}
/>;
```

The client must send the page's own user's bearer in the `Authorization` header: a frame path and a lease are given only to that user, and never to a cookie.

## Props

| Prop | Default | |
|---|---|---|
| `client` | required | A `LoomcycleClient`, or anything with its `exposureFrame`, `leaseExposure` and `releaseExposureLease` (and, optionally, `getExposure`, to read the person's role). |
| `baseUrl` | required | The server's base URL, the one the client was made with. |
| `exposureId` / `surface` | one required | The page: its id, or the `surface` event's payload. |
| `role` | read | The person's role on a shared surface: `owner`, `participant` or `viewer`. Without it the frame reads it with `getExposure` when the client has it. Set on the wrapper as `data-role`. |
| `colorScheme` | the browser's | `light` or `dark`. |
| `locale` | the browser's | A BCP 47 tag. |
| `reducedMotion` | the browser's | |
| `muted` | the page's own, on | Whether the page's sounds are off: pass what `onMuted` last said for this surface. The person's press on the page holds until this prop changes. |
| `tokens` | none | Your design tokens, name → CSS value. |
| `height` | `"auto"` | A number is a fixed height in pixels. `"auto"` follows the height the page asks for, inside the bounds. `"fill"` takes the container's height. |
| `minHeight`, `maxHeight` | 80, 2000 | The bounds a page's `size` is clamped to. |
| `hidden` | `false` | Keep the frame mounted and loaded, tell the page it is off screen, hide it and take it out of the tab order. |
| `lease` | on | `false` takes no lease. `{ttlS, releaseOnUnmount}` sets its length (default 300 seconds, renewed at half) and whether unmounting ends it (default yes). |
| `title` | the page's title | The frame's accessible name. |
| `className`, `style` | | For the wrapping `<div>`. |
| `fallback` | nothing | Drawn until the frame path is minted, and after a mint that failed. |
| `onReady` | | The page listens and has the context. |
| `onTitle(title)` | | The page's title: plain text, at most 200 characters. |
| `onAttention()` | | The page changed while hidden. Once per hidden period. |
| `onMuted(muted)` | | The person turned the page's sounds off or on. Keep it for the surface if you want it to last. |
| `onSize(height)` | | The height the page wants, clamped to the bounds. Called in every height mode. |
| `onRole(role)` | | The person's role, once known: the prop, or what the frame read. A read that failed reports nothing. |
| `onError(err, stage)` | | `stage` is `"frame"` (the mint failed; nothing is shown) or `"lease"` (the lease was refused; the page still shows). |

## Tokens

The page sets each token that passes its checks as the CSS property `--lc-<name>` and reads these: `accent`, `accent-fg`, `bg`, `fg`, `muted`, `card`, `border`, `radius`, `font-body`, `font-heading`. A name is `[a-z0-9-]{1,48}`; a value is at most 200 characters and may hold no `url(` and none of `; { } < > \`. The page drops a token that breaks a rule and keeps the rest. At most 64 tokens.

A surface whose agent set a design system draws that design, not your tokens, unless the design says `blend_host: true`; then your colours, fonts and radius are kept and the design gives the sizes, spacing and component styles.

## A canvas host

A host that pans and zooms many frames (a node canvas) usually wants this:

```tsx
<SurfaceFrame
  client={client}
  baseUrl={baseUrl}
  exposureId={node.exposureId}
  height="fill"            // the node gives the size
  hidden={!node.onScreen}  // culled or collapsed: still loaded, told hidden
  onAttention={() => badge(node.id)}
/>
```

- The `width` and `height` sent to the page are the frame's layout size, before any CSS `transform`. A zoomed canvas does not change them.
- The frame reports off screen by itself when it leaves the viewport or the tab is hidden. `hidden` is for what only the host knows.
- Changing `hidden` never reloads the page. Changing `exposureId`, `baseUrl` or `client` mints a new frame path and loads it again.

## A shared surface

An agent, or the page's owner with `setExposureMembers`, can share a surface with other users of the same tenant, each a `participant` (sees and acts) or a `viewer` (sees only). A member shows it with `SurfaceFrame` exactly as the owner does, with a client that sends **the member's own** bearer: the frame path and the lease are minted for them. The owner's bearer and frame path never reach the member's browser.

```tsx
// Bob's app: the surfaces shared with Bob, each labelled.
const shared = await bobClient.listExposures({ shared: true });

{shared.map((s) => (
  <figure key={s.exposure_id}>
    <figcaption>{s.title}: shared by {s.owner}, {s.role}</figcaption>
    <SurfaceFrame client={bobClient} baseUrl={baseUrl} exposureId={s.exposure_id} role={s.role} />
  </figure>
))}
```

- The frame reads the role once per mount (when you pass no `role`). A role changed while the page is open shows in the page at once, but not in `data-role` or `onRole` until the frame mounts again. An answer that names no role and shows no run or workspace (an older server, read by a member) leaves the role unknown: no `data-role`, no `onRole`.
- The page learns the person's role from the server and draws a viewer's controls off itself; the server refuses a viewer's gesture whatever the page does. The `role` prop and `data-role` are for your labels and styles, never a permission.
- A member's lease keeps the page from closing idle; a participant's also keeps the owner's parked run, a viewer's does not. A member's release ends nothing: the lease lapses.
- A member removed, or their group membership ended, loses the page within seconds: the frame's next request answers 404 and the page shows it closed.
- A persistent surface (one that outlives its run) shows a band, drawn by the page itself, while no agent serves it: what a person does then is kept for the agent's next run.

## The lease

A page with no lease closes when nobody uses it for its idle timeout, and a frame path is valid for ten minutes on its own. So the frame takes a lease on mount and renews it.

- One lease per page and client, however many frames show the page. It is released a moment after the last of them unmounts, so a frame that unmounts and mounts again at once keeps it.
- loomcycle ends a lease for every client at once. If the same user may pin the page from another tab or device, pass `lease={{ releaseOnUnmount: false }}`; the lease then lapses by itself.
- A lease the server refuses for good (`403 leases_off`, or a closed page's `404`) is reported once through `onError` and not asked for again. The page still shows, for ten minutes with leases off.
- A frame path does not outlive its mint by more than the server's `workspace.expose.max_lease_s` (8 hours by default). To show a page longer, mount the frame again with a new React `key`.

## What it will not do

The page is content a model wrote, shown to a person. The frame treats it so:

- The sandbox is `allow-scripts` alone. The page runs in an opaque origin and cannot reach your app's DOM, storage or cookies. There is no prop to widen it.
- `allow` names full screen and picture-in-picture alone, so a person can enlarge a video of the page (a browser asks for their gesture). Full screen works in Chromium-based browsers; Firefox and Safari refuse it to every sandboxed frame, and a video plays in the page there. If your app is itself framed, or sends a `Permissions-Policy`, both must allow the two as well.
- A message counts only when its source is the frame's own window and it carries `fluidHost: 1`. Of its fields, only a finite `height` and a string `title` are read.
- Nothing from the page is opened, navigated to, run or drawn as HTML. `onTitle` gives you text: render it as text.
- The frame path carries a capability. It is put in the frame's `src` and nowhere else: not in a callback, not in a log. Do not read it back out of the DOM into your own logs.
- No credential is sent to the page. Tokens are CSS values, and the page never passes them to the agent.

## Without React

The message helpers are exported for a host that draws its own frame: `contextMessage`, `visibilityMessage`, `parsePageMessage` and `clampHeight`. Check `event.source === frame.contentWindow` yourself before calling `parsePageMessage(event.data)`.

## Development

```bash
npm ci
npm run typecheck
npm test
npm run build:lib
```

Published by the `fluid-host-v*` tag (`.github/workflows/publish-fluid-host.yml`); the tag must match `package.json`'s version.
