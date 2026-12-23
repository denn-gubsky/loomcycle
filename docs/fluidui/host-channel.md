# The host channel, `$host`, tokens (RFC HM P3)

[FluidUI](../FLUIDUI.md)

The page and the client that frames it exchange a small fixed set of `postMessage` messages, each an object with `fluidHost: 1` and a `type`. Everything is data. Neither side acts on anything else, and no credential travels. An older client, or none, sends nothing; the page then uses its own defaults and the system's settings. loomboard's note `/loomboard/plans/fluidui-surfaces` §6 is the client's half.

A host that is a React app does not have to write that half: the npm package `@loomcycle/fluid-host` (`packages/fluid-host`) has a `SurfaceFrame` component that mints the frame path, holds the page's lease while mounted, draws the sandboxed frame and speaks this protocol, with props for the tokens, the colour scheme, the locale, a fixed or automatic height and a frame kept mounted but hidden. Its README has the props and an example.

**Client to page.** The page takes a message only when the browser marks it trusted, it comes from the page's parent window (`event.source === window.parent`, and the page is framed), it carries `fluidHost: 1`, and its type is one of these two. Anything else is ignored silently. The client sends with `targetOrigin "*"`, because the page's origin is opaque.

- `context`, at load (after the page's `ready`) and whenever a field changes: `{color_scheme, locale, width, height, reduced_motion, muted?, tokens?}`. The page checks each field on its own, and a bad field counts as not given while the others still apply:
  - `color_scheme` is `light` or `dark` and sets the page's theme;
  - `locale` is a BCP 47 tag of at most 35 characters and sets `<html lang>`;
  - `width` and `height` are numbers from 0 to 100000;
  - `reduced_motion` is a boolean and overrides the system setting for the page's animations;
  - `muted` is a boolean and turns the page's [sounds](effects.md#sounds) off or on. A value the client sends again changes nothing, so that it does not undo the person's own press on the page.

  A context is whole: tokens it no longer sends are removed.
- `visibility {visible}`, when the surface goes on or off screen.

**Page to client.** Posted to `"*"`; the client checks `event.source === frame.contentWindow` and `fluidHost === 1`, and never takes a command, a URL to open or HTML from the page.

- `ready`: sent at load, when the page listens. The client sends `context` now.
- `size {height}`: the height the page's content wants, in whole pixels, for an inline card. It is sent when the height changes (debounced 100 ms), and it can shrink. The client clamps it to its own bounds.
- `title {title}`: the tree root's `title` prop after `$host` substitution, trimmed, plain text of at most 200 characters, sent when it changes. A tree without a root `title` sends none.
- `mute {muted}`: the person turned the page's sounds off or on. A client that wants the choice to last keeps it for the surface and sends it in the next `context`.
- `attention {}`: the tree changed while the last `visibility` said hidden, sent once per hidden period. The client may mark its tab.

**Tokens.** The client's design tokens make a surface look at home: the page sets each one that passes as a CSS custom property `--lc-<name>` on its root. The rules:

- at most 64 tokens;
- a name is `[a-z0-9-]{1,48}`;
- a value is at most 200 characters, with none of `; { } < > \` or a control character, and with no `url(`, `expression(`, `@import`, `image-set(`, `image(`, `src(`, `element(` or `cross-fade(` (ignoring case).

A token that breaks a rule is dropped; the rest are kept. The page's stylesheet reads these, each falling back to its own value in light and dark: `accent`, `accent-fg`, `bg`, `fg`, `muted`, `card`, `border`, `radius`, `font-body`, `font-heading`. Any other name is set and unused. Tokens are never published to the agent, and the core refuses a state that carries them.

**`$host` in text.** The props `text`, `label`, `title`, `placeholder`, `alt` and `submit_label` may hold `$host.locale`, `$host.color_scheme`, `$host.width`, `$host.height`, `$host.reduced_motion` or `$host.visible`. The page replaces each whole token (one not followed by a letter, digit or `_`) with its value, as text, never as HTML. The value is empty while the client has not said it. Any other `$host.<name>` stays as written. The page draws the tree again only when a `$host` key its text names has changed, so a focused input keeps its focus on any other context change.

**`host` on state.** The page posts the context without tokens, plus `visible`, on `./_fluid/state` under `host` (debounced 1 second; a throttled post is retried). The core keeps only `color_scheme`, `locale`, `width`, `height`, `reduced_motion` and `visible`, and checks each against the same rules. The agent reads it with `Surface op=state` (see [Reading the page](reading-the-page.md#reading-the-page-surface-opstate)) to shape the UI for this person and device: write in their language, and use fewer columns on a narrow screen.

The page's content security policy is unchanged: `postMessage` and setting CSS properties need no source.
