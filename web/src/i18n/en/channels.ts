import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the Channels page (RFC HQ P9b): the page and its list
// (pages/ChannelsView.tsx, pages/channels/sections.ts), the right pane
// (pages/channels/ChannelDetail.tsx, MessageList.tsx), its forms
// (pages/channels/forms.tsx) and the create / edit modal
// (components/ChannelEditModal.tsx). Channel names, message bodies and the wire
// values shown as code (scope, semantic, mode, source) are data and stay as they are.
//
// Some plurals repeat one form under `one` and `other` ("1 channels" in an
// aria-label): that is the English this page has always written; the
// translations agree with the number.
export const channels = {
  // The page (ChannelsView).
  "channels.page.title": "Channels",
  "channels.page.loadFailed": "Failed to load channels: {error}",
  "channels.page.confirmDelete":
    'Delete channel "{name}"? This also removes its persisted messages + cursors.',
  "channels.page.count": { one: "{count} channel", other: "{count} channels" },
  "channels.page.reload": "Reload the channels",
  "channels.page.newTitle": "Declare a new channel",
  "channels.page.new": "+ New",
  "channels.page.listPane": "channel list",
  "channels.page.filter": "filter by name or description…",
  "channels.page.filterLabel": "Filter channels by name or description",
  "channels.page.tree": "Channels",
  "channels.page.noMatch": "nothing matches the filter",
  "channels.page.none": "no channels",
  "channels.page.crumb": "Channels",
  "channels.page.emptyHelp":
    "No channels yet. Declare one here, with the ChannelDef tool, or under channels: in loomcycle.yaml.",
  "channels.page.selectHelp": "Select a channel to see its recent messages, or to publish, broadcast or await.",
  "channels.page.sectionCount": { one: "{count} channels", other: "{count} channels" },

  // The list's sections (pages/channels/sections.ts SECTIONS).
  "channels.section.runtime": "runtime",
  "channels.section.runtime.title": "Created at runtime: editable and deletable here",
  "channels.section.yaml": "yaml",
  "channels.section.yaml.title": "Declared in the operator yaml: change the yaml and restart",
  "channels.section.workspace": "workspaces",
  "channels.section.workspace.title": "Declared by a workspace for its run and its application: read-only here",
  "channels.section.system": "system",
  "channels.section.system.title": "_system/* channels the runtime itself publishes to",
  "channels.section.orphan": "orphan",
  "channels.section.orphan.title": "Messages kept for a channel nothing declares any more",
  "channels.section.documents": "document feeds",
  "channels.section.documents.title": "One change feed per edited document",

  // A workspace's group in the "workspaces" section: its title, part by part.
  "channels.workspace.name": "workspace {name}",
  "channels.workspace.id": "id {id}",
  "channels.workspace.tenant": "tenant {tenant}",
  "channels.workspace.run": "run {run}",

  // A channel's row (ChannelRow): its marks and its title.
  "channels.row.held": { one: "{count} held", other: "{count} held" },
  "channels.row.hold": "hold",
  "channels.row.holdTitle": "Publishes are kept until released",
  "channels.row.awaitingHooks": { one: "{count} awaiting hooks", other: "{count} awaiting hooks" },
  "channels.row.awaitingHooksTitle": "Waiting for the channel's hooks",
  "channels.row.from": "from {from}",
  "channels.row.fromAgent": "The agent publishes; the workspace's application reads",
  "channels.row.fromRuntime": "The runtime's notices about the workspace",
  "channels.row.fromApp": "The workspace's application publishes; the agent reads",
  "channels.row.wake": "wake",
  "channels.row.wakeTitle": "A message wakes the parked run",
  "channels.row.messages": { one: "{count} message", other: "{count} messages" },
  "channels.row.messagesLabel": { one: "{count} messages", other: "{count} messages" },

  // The right pane (ChannelDetail).
  "channels.detail.releaseTitle": "Hand held messages to the subscribers",
  "channels.detail.release": "Release…",
  "channels.detail.edit": "Edit",
  "channels.detail.deleteTitle": "Delete the channel, its messages and its cursors",
  "channels.detail.delete": "Delete",
  "channels.detail.workspaceNote":
    "Declared by workspace {name} for the run that opened it and the workspace's application. Only they write it; this page reads its messages and moves no cursor.",
  "channels.detail.key.source": "source",
  "channels.detail.key.scope": "scope",
  "channels.detail.key.semantic": "semantic",
  "channels.detail.key.publisher": "publisher",
  "channels.detail.key.period": "period",
  "channels.detail.key.defaultTtl": "default ttl",
  "channels.detail.key.maxMessages": "max messages",
  "channels.detail.key.hold": "hold",
  "channels.detail.key.hooks": "hooks",
  "channels.detail.key.messages": "messages",
  "channels.detail.key.oldest": "oldest",
  "channels.detail.key.newest": "newest",
  "channels.detail.key.workspace": "workspace",
  "channels.detail.key.tenant": "tenant",
  "channels.detail.key.state": "state",
  "channels.detail.key.ownerRun": "owner run",
  "channels.detail.key.agentName": "agent's name",
  "channels.detail.key.storedAs": "stored as",
  "channels.detail.key.from": "from",
  "channels.detail.key.wakes": "wakes the run",
  "channels.detail.key.listened": "listened to",
  "channels.detail.key.maxPerMinute": "max per minute",
  "channels.detail.key.maxBytes": "max bytes",
  "channels.detail.key.schema": "schema",
  "channels.detail.seconds": "{n}s",
  "channels.detail.holdValue": {
    one: "yes — {count} held until released",
    other: "yes — {count} held until released",
  },
  "channels.detail.hooksTitle": "Each message is decided by the channel's hooks before anyone sees it.",
  "channels.detail.hooksAwaiting": " — {count} awaiting",
  "channels.detail.yes": "yes",
  "channels.detail.no": "no",
  "channels.detail.noOnDemand": "no — read on demand",
  "channels.detail.tabs": "Channel",
  "channels.detail.tab.messages": "messages {count}",
  "channels.detail.tab.publish": "publish",
  "channels.detail.tab.broadcast": "broadcast",
  "channels.detail.tab.await": "await",
  "channels.detail.tab.release": "release {count}",
  "channels.detail.peekNote": "the {count} most recent, scope=global — a peek, which moves no cursor",
  "channels.detail.loading": "loading…",
  "channels.detail.reload": "Reload",
  "channels.detail.peekFailed": "Peek failed: {error}",
  "channels.detail.peekHint":
    "Peek through this endpoint addresses scope=global. For scope=user / scope=agent channels, peek via the per-user / per-agent route.",
  "channels.detail.noGlobalMessages": "No messages in scope=global.",

  // A workspace channel's messages (WorkspaceMessages).
  "channels.wsMessages.label": "Messages",
  "channels.wsMessages.note": "oldest first, {count} at a time — a read, which moves no cursor",
  "channels.wsMessages.failed": "Reading the messages failed: {error}",
  "channels.wsMessages.none": "No messages.",
  "channels.wsMessages.next": "Next {count}",

  // MessageList: a workspace channel's sentinel publishers.
  "channels.message.byApp": "the application",
  "channels.message.byRuntime": "the runtime",

  // The forms (pages/channels/forms.tsx), shared labels first.
  "channels.form.payload": "payload (JSON)",
  "channels.form.deliverAt": "deliver_at (optional, RFC3339)",
  "channels.form.channels": "channels (comma / newline separated)",
  "channels.form.scope": "scope",
  "channels.form.payloadRequired": "payload is required (non-empty JSON value).",
  "channels.form.payloadInvalid": "payload is not valid JSON: {error}",
  "channels.form.payloadNull": "payload may not be null.",
  "channels.form.channelRequired": "at least one channel is required.",
  "channels.form.scopeIdRequired": "scope_id is required for scope={scope}.",

  "channels.release.count": "count",
  "channels.release.countInvalid": "count must be a positive integer.",
  "channels.release.releasing": "Releasing…",
  "channels.release.submit": "Release",
  "channels.release.released": { one: "Released {count} message", other: "Released {count} messages" },
  "channels.release.held": { one: "{count} still held", other: "{count} still held" },
  "channels.release.result": "{released}; {held}.",

  "channels.publish.deliverAtHint": "2026-01-01T00:00:00Z — omit for publish now",
  "channels.publish.done": "Published {id}.",
  "channels.publish.doneDeferred": "Published {id} (deferred to {at}).",
  "channels.publish.publishing": "Publishing…",
  "channels.publish.submit": "Publish",

  "channels.broadcast.tooMany": "too many channels ({count}); the server caps a broadcast at {max}.",
  "channels.broadcast.deliverAtHint": "2026-01-01T00:00:00Z — omit for broadcast now",
  "channels.broadcast.result": "Broadcast: {published} published, {failed} failed.",
  "channels.broadcast.deferred": " (deferred → {at})",
  "channels.broadcast.broadcasting": "Broadcasting…",
  "channels.broadcast.submit": "Broadcast",

  "channels.await.tooMany": "too many channels ({count}); the server caps an await at {max}.",
  "channels.await.nInvalid": "n must be a positive integer for mode=at_least.",
  "channels.await.waitInvalid": "wait_ms must be an integer between 0 and 60000.",
  "channels.await.maxInvalid": "max_messages must be a non-negative integer.",
  "channels.await.mode": "mode",
  "channels.await.wait": "wait_ms (≤ 60000)",
  "channels.await.max": "max_messages (optional)",
  "channels.await.maxHint": "per channel",
  "channels.await.satisfied": "Satisfied (mode={mode}).",
  "channels.await.timedOut": "Timed out (mode={mode}).",
  "channels.await.messages": { one: "{count} message", other: "{count} messages" },
  "channels.await.fired": { one: "{count} fired channel", other: "{count} fired channels" },
  "channels.await.summary": "{messages} across {channels}.",
  "channels.await.firedMark": "fired",
  "channels.await.msgs": { one: "{count} msg", other: "{count} msgs" },
  "channels.await.probing": "Probing… (up to {ms}ms)",
  "channels.await.submit": "Await",

  // The create / edit modal (components/ChannelEditModal.tsx).
  "channels.modal.create": "Create channel",
  "channels.modal.edit": "Edit channel · {name}",
  "channels.modal.name": "Name",
  "channels.modal.namePlaceholder": "briefing-ready",
  "channels.modal.description": "Description",
  "channels.modal.descriptionPlaceholder": "Researcher signals editor that a new briefing is ready",
  "channels.modal.scope": "Scope",
  "channels.modal.semantic": "Semantic",
  "channels.modal.ttl": "Default TTL (seconds; 0 = no TTL)",
  "channels.modal.maxMessages": "Max messages (0 = unbounded)",
  "channels.modal.hold": "Hold (breakpoint)",
  "channels.modal.holdHint":
    "Publishes are stored but never delivered until you release them — one at a time from the channel page.",
  "channels.modal.hooks": "Hooks",
  "channels.modal.hooksHint":
    "Decide each message published to this channel before anyone sees it: deliver it, rewrite it or drop it. They run in order, so delivery may be reordered. The server must run channel hooks.",
  "channels.modal.cancel": "Cancel",
  "channels.modal.saving": "Saving…",
  "channels.modal.createSubmit": "Create",
  "channels.modal.save": "Save",
  "channels.modal.noExisting": "edit mode requires an existing channel",
  "channels.modal.yamlImmutable":
    "This channel is declared in the loomcycle yaml — edit the yaml + restart instead of changing it from the UI.",
  "channels.modal.nameInUse": "A channel with that name already exists.",
  "channels.modal.notFound": "Channel not found in the runtime substrate.",
  "channels.modal.hookInvalid": "A hook cannot be attached: {detail}",
} as const satisfies Catalog;
