# FluidUI: surfaces an agent reshapes while the person uses them

A **surface** is a page an agent shows its user, drawn by the runtime from a UI tree the agent sends, and changed by the agent while the person uses it. The person presses, picks and types; what they do comes back to the agent as messages on the workspace's channels, published by the runtime as the person's own. The page morphs from one state to the next, because each node keeps its identity across changes.

Use a surface when a page answers better than text: a quiz or a game, a choice among pictures, a form, a step-by-step flow, a value to tune with a slider. FluidUI is RFC HM; it is carried on workspaces (RFC GW), pages shown to the user (RFC GW §5.3, RFC HI) and workspace channels (RFC HL).

The rest of this guide is one page per topic in [`fluidui/`](fluidui/). Describe a change on the page it belongs to, not here.

## The basics

| Page | What it covers |
|---|---|
| <a id="what-a-surface-is"></a><a id="turning-it-on"></a><a id="the-tool"></a><a id="worked-example-who-am-i"></a><a id="see-also"></a>[Getting started](fluidui/getting-started.md) | What a surface is, how to turn it on, the tool, and a worked example. |
| <a id="the-tree-and-catalog-v1"></a><a id="patches-and-revisions"></a>[The tree, the catalog and patches](fluidui/tree-and-catalog.md) | Node types, patches and revisions. |
| <a id="events-and-wake"></a>[Events and wake](fluidui/events.md) | What a person does, and how it reaches the agent. |
| <a id="reading-the-page-surface-opstate"></a><a id="a-picture-of-the-surface-surface-opsnapshot-rfc-ie"></a>[Reading and picturing the page](fluidui/reading-the-page.md) | `Surface op=state` and `op=snapshot`. |
| <a id="security-model"></a>[Security model](fluidui/security.md) | What a surface can and cannot do. |

## Look and behaviour

| Page | What it covers |
|---|---|
| <a id="pictures"></a>[Pictures](fluidui/pictures.md) | Images on a surface. |
| <a id="video-and-sound"></a>[Video and sound](fluidui/video-and-sound.md) | Clips and their players on a surface. |
| <a id="lottie-animations"></a>[Lottie animations](fluidui/lottie.md) | The `lottie` node: a vector animation from a file, and playing a part of it as an effect. |
| <a id="motion-on-a-node"></a>[Motion on a node](fluidui/motion.md) | `motion`: how a node enters, draws the eye, or keeps moving. |
| <a id="effects-at-a-gesture-and-on-a-data-change"></a>[Effects](fluidui/effects.md) | `effects` on an event and `when` on a node: draw the eye, play a sound or a part of a Lottie animation at a press or when the data changes, for the other people too (`share`) or from the agent (`op=effect`). |
| <a id="prepared-reactions-then-and-custom-components-rfc-hm-p2"></a>[Prepared reactions and custom components](fluidui/reactions-and-components.md) | `then`, and `x-<name>` components. |
| <a id="the-host-channel-host-tokens-rfc-hm-p3"></a>[The host channel](fluidui/host-channel.md) | `$host` and theme tokens. |
| <a id="design-systems-and-themes-rfc-hm-amendment-4"></a><a id="a-tenants-own-design-systems"></a><a id="a-tenants-own-fonts"></a>[Design systems, themes and fonts](fluidui/design-systems.md) | A tenant's own look. |

## Live data

| Page | What it covers |
|---|---|
| <a id="live-data-the-data-model-from-stat-gauge-and-clock-rfc-hr-p1"></a><a id="chart-and-table-rfc-hr-p5"></a><a id="map-rfc-hr-p7"></a>[Live data, charts and maps](fluidui/live-data.md) | The data model, `from`, stat, gauge, clock, chart, table and map. |
| <a id="feeds-a-channel-a-route-or-an-mcp-tool-keeps-the-data-current-rfc-hr-p2p4"></a><a id="a-workspace-program-posts-data-rfc-hr-p6"></a>[Feeds](fluidui/feeds.md) | Data from a channel, a route, an MCP tool or a workspace program. |

## Sharing

| Page | What it covers |
|---|---|
| <a id="several-people-in-one-surface-rfc-ih-p1-p2-p3"></a>[Several people in one surface](fluidui/shared-surfaces.md) | Who may join, what each sees, and acting at once. |
| <a id="a-surface-that-outlives-its-run-rfc-ih-p4a-p4b"></a>[A surface that outlives its run](fluidui/persistent-surfaces.md) | Parked surfaces, and how an event starts a run. |
