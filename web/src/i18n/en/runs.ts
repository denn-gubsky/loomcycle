import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the runs area (RFC HQ P8a): the new-run page and its three modes
// (RunView, RunForm, FanOutForm, OrchestratorView, EnsembleDashboard), the live
// run pane and its terminal (LiveRunPane, TerminalTranscript, RunMetricsBar,
// AclRemovedNotice, ContextMethodBadge, InboxDownloadButton), the runs list
// (AgentsView, AgentsTreePanel, AgentsTree, RunDetail, Breadcrumbs, ViewToggle,
// DraftPanel, InteractiveSessionsPanel), the interrupt inbox (InterruptInbox),
// CaptureDisabledBadge, and the lines lib/compactionMethod, lib/fileCaptured
// and lib/transcription build.
//
// A few plurals repeat one form under `one` and `other` ("1 runs launched"):
// that is the English the page has always shown, kept as it was; the
// translations agree with the number.
export const runs = {
  // Shared words.
  "runs.common.refreshing": "refreshing…",
  "runs.common.loading": "loading…",
  "runs.common.optional": "optional",
  "runs.common.saving": "Saving…",
  "runs.common.unknownAgent": "(unknown agent)",
  "runs.common.runList": "run list",
  "runs.common.prompt": "prompt",

  // A run's status, as the wire names it (chips, the status filter, dots).
  "runs.status.idle": "idle",
  "runs.status.configured": "configured",
  "runs.status.queued": "queued",
  "runs.status.running": "running",
  "runs.status.completed": "completed",
  "runs.status.failed": "failed",
  "runs.status.cancelled": "cancelled",
  "runs.status.rejected": "rejected",
  "runs.status.all": "all runs",

  // An interrupt's priority.
  "runs.priority.urgent": "urgent",
  "runs.priority.high": "high",
  "runs.priority.normal": "normal",
  "runs.priority.low": "low",

  // Short times: a row's age, an interrupt's time left.
  "runs.time.secondsAgo": "{n}s ago",
  "runs.time.minutesAgo": "{n}m ago",
  "runs.time.hoursAgo": "{n}h ago",
  "runs.time.seconds": "{n}s",
  "runs.time.minutes": "{n}m",
  "runs.time.hours": "{n}h",
  "runs.time.days": "{n}d",
  "runs.time.now": "now",

  // RunView: the new-run page.
  "runs.view.title": "New run",
  "runs.view.mode": "Mode",
  "runs.view.mode.single": "Single",
  "runs.view.mode.single.title": "One agent, one prompt, a live transcript you can steer",
  "runs.view.mode.fanout": "Fan-out",
  "runs.view.mode.fanout.title": "N independent runs side by side in a live grid",
  "runs.view.mode.orchestrator": "Orchestrator",
  "runs.view.mode.orchestrator.title": "One parent agent that spawns a live tree of children",
  "runs.view.agentsError": "Failed to load agents: {error}",
  "runs.view.formRail": "run form",
  "runs.view.collapseForm": "run form (give the terminal the full width)",
  "runs.view.singleRun": "single run",
  "runs.view.startRun": "start a run",
  "runs.view.draftSaved": "Draft saved — nothing has run yet.",
  "runs.view.draftReview": "Review, edit or start it",
  "runs.view.draftError": "Could not save the draft: {error}",
  "runs.view.launched": { one: "{count} runs launched", other: "{count} runs launched" },
  "runs.view.newBatch": "New batch",

  // RunForm.
  "runs.form.pickAgent": "Pick an agent.",
  "runs.form.enterPrompt": "Enter a prompt.",
  "runs.form.metadataObject": "metadata must be a JSON object",
  "runs.form.metadataError": "metadata JSON: {error}",
  "runs.form.agent": "agent",
  "runs.form.agentPlaceholder": "— pick an agent —",
  "runs.form.promptPlaceholder": "What should the agent do?",
  "runs.form.advanced": "advanced",
  "runs.form.tierPlaceholder": "optional (must match a configured tier)",
  "runs.form.hostsHint": "— comma-separated; empty = no narrowing; narrows the operator list, never widens",
  "runs.form.denyAllHosts": "deny all network hosts for this run",
  "runs.form.wsf.default": "(default)",
  "runs.form.wsf.drop": "drop (only allowed-host results)",
  "runs.form.wsf.keep": "keep (full result set)",
  "runs.form.metadata": "metadata (JSON object, optional)",
  "runs.form.interactive":
    "interactive session — stays alive for steering (pair with an unbounded-iterations agent; Cancel to end)",
  "runs.form.running": "Running…",
  "runs.form.run": "Run agent",
  "runs.form.saveDraft": "Save as draft",
  "runs.form.saveDraft.title":
    "Store this run without starting it — no slot, no budget — to review, edit and start later from the runs list",

  // FanOutForm.
  "runs.fanout.noRows": "Add at least one row with an agent and a prompt.",
  "runs.fanout.user": "user_id (shared, optional)",
  "runs.fanout.agentPlaceholder": "— agent —",
  "runs.fanout.promptPlaceholder": "prompt for this run",
  "runs.fanout.removeRow": "remove row",
  "runs.fanout.addRun": "+ add run",
  "runs.fanout.launchAll": "Launch all",

  // OrchestratorView.
  "runs.orchestrator.parent": "Orchestrator (parent)",
  "runs.orchestrator.tree": "Spawned tree",
  "runs.orchestrator.treeCount": "Spawned tree ({count})",
  "runs.orchestrator.noUser": "Set a {field} in the form's advanced section to track the spawned children.",
  "runs.orchestrator.noChildren":
    "No spawned agents yet — they appear here as the orchestrator calls Agent.parallel_spawn.",

  // InteractiveSessionsPanel.
  "runs.sessions.show": "Show interactive sessions",
  "runs.sessions.hide": "Hide interactive sessions",
  "runs.sessions.count": { one: "{count} interactive session", other: "{count} interactive sessions" },
  "runs.sessions.none": "No interactive sessions.",
  "runs.sessions.current": "Currently open",
  "runs.sessions.openIn": "Open {agent} in the terminal",
  "runs.sessions.open": "open",

  // LiveRunPane.
  "runs.live.busyTool": "running {tool}…",
  "runs.live.busyModel": "waiting for the model…",
  "runs.live.compact": "Compact",
  "runs.live.compact.wait": "Wait for the current turn to finish, then compact",
  "runs.live.compact.title": "Summarize the conversation to free up context, then continue",
  "runs.live.stop": "Stop",
  "runs.live.stop.title": "Stop the run",
  "runs.live.noRun": "No run yet.",
  "runs.live.awaiting": "● agent is idle — waiting for your input",
  "runs.live.placeholder.wait": "Wait for the turn to finish…",
  "runs.live.placeholder.resume": "Type to continue…",
  "runs.live.placeholder.steer": "Steer the running agent…",
  "runs.live.placeholder.continue": "Continue the conversation…",
  "runs.live.model.title": "serving model: {model}",
  "runs.live.mcp": "MCP ({count})",
  "runs.live.mcp.title": { one: "{count} MCP server(s) reached", other: "{count} MCP server(s) reached" },
  "runs.live.send": "Send",
  "runs.live.send.title": "Send — Enter (Shift+Enter for newline)",
  "runs.live.interruption": "interruption",
  "runs.live.waitingForInput": "(the agent is waiting for input)",
  "runs.live.answer": "Answer",

  // Answering an interrupt (the live pane and the inbox).
  "runs.answer.other": "Other answer",
  "runs.answer.otherPlaceholder": "Other answer…",
  "runs.answer.recommended": "Recommended",
  "runs.answer.acceptable": "Acceptable",
  "runs.answer.recommendedLevel": "Recommended by the agent: {level} of 1",
  "runs.answer.placeholder": "Type your answer…",
  "runs.answer.required": "Answer is required for free-text interrupts.",
  "runs.answer.submitting": "Submitting…",
  "runs.answer.submit": "Submit answer",

  // RunMetricsBar.
  "runs.metrics.serving.title": "Provider/model that served the latest call",
  "runs.metrics.input.title": {
    one: "Input tokens, summed over {count} call(s)",
    other: "Input tokens, summed over {count} call(s)",
  },
  "runs.metrics.input.cache": " — plus {cache} read from the prompt cache",
  "runs.metrics.output.title": "Output tokens, summed over the run",
  "runs.metrics.average": "{rate} tok/s over {tokens} output tokens in {seconds}s of generation",
  "runs.metrics.estimate": "~{rate} tok/s",
  "runs.metrics.estimate.title":
    "An estimate for the call still streaming (its text at about 4 characters a token, since the call started); the measured rate replaces it when the call finishes.",
  "runs.metrics.estimate.average": " Run average so far: {average}.",
  "runs.metrics.rate": "{rate} tok/s",
  "runs.metrics.rateAverage": "{rate} tok/s avg",
  "runs.metrics.average.title": "Average output tokens per second over the run: {average}.",
  "runs.metrics.latest.title": "Output tokens per second of the latest model call. Run average: {average}.",
  "runs.metrics.ctx": "ctx {used}",
  "runs.metrics.ctx.unknown.title": "{used} tokens in the latest prompt (window unknown)",
  "runs.metrics.ctx.gauge": "ctx {used} / {max} ({pct}%)",
  "runs.metrics.ctx.empty": "ctx — / {max}",
  "runs.metrics.ctx.filled.title": "the latest prompt filled {used} of a {max}-token context window",
  "runs.metrics.ctx.empty.title": "{max}-token context window — nothing measured yet",

  // AclRemovedNotice.
  "runs.acl.removed": {
    one: "Your access rules withheld a tool from this run: {tools}. The agent cannot call it.",
    other: "Your access rules withheld {count} tools from this run: {tools}. The agent cannot call them.",
  },

  // TerminalTranscript: the meta lines.
  "runs.terminal.awaiting": "idle — waiting for operator input",
  "runs.terminal.queued.userCap": "queued — waiting on your run cap",
  "runs.terminal.queued.tenantCap": "queued — waiting on your tenant's run cap",
  "runs.terminal.queued.subRunCap": "queued — waiting for a free sub-agent slot",
  "runs.terminal.queued.walkLimit": "queued — waiting for a place in the team's walk group",
  "runs.terminal.queued.slot": "queued — waiting for a run slot",
  "runs.terminal.position": ", position {n}",
  "runs.terminal.admitted": "admitted after {seconds} s",
  "runs.terminal.provider": "provider",
  "runs.terminal.callQueued": "model call queued on {provider} — {why}{position}",
  "runs.terminal.callQueued.models": "waiting for its model to load",
  "runs.terminal.callQueued.slot": "waiting for a slot",
  "runs.terminal.callAdmitted": "model call on {provider} started after {seconds} s",
  "runs.terminal.subagent": "sub-agent",
  "runs.terminal.released": "⏵ {who} released — {status}",
  "runs.terminal.ended": "ended",
  "runs.terminal.held": "⏸ {who} is held for review{by}{round} — rule on it on its run",
  "runs.terminal.heldBy": " by {who}",
  "runs.terminal.round": ", round {n}",
  "runs.terminal.compacted": "↯ context compacted{sizes}",
  "runs.terminal.evicted": {
    one: "✂ evicted {count} tool result{freed}{reason}",
    other: "✂ evicted {count} tool results{freed}{reason}",
  },
  "runs.terminal.evictRequested": {
    one: "eviction of {count} tool result requested{reason}",
    other: "eviction of {count} tool results requested{reason}",
  },
  "runs.terminal.evictFreed": " (−{chars} chars)",
  "runs.terminal.limit": "{icon} token budget ({severity}): {who} used {used}/{limit} {when}",
  "runs.terminal.limit.month": "this month",
  "runs.terminal.limit.window": "this {window}",
  "runs.terminal.limit.binding": "on this binding",
  // A workspace program's model budget (RFC IO): scope app_binding, id <workspace_id>#<binding>.
  "runs.terminal.limit.appBinding": "the workspace program on {id}",
  // An app_call event (RFC IO): one call a workspace program made through its run.
  "runs.terminal.appCall.ok": "ok",
  "runs.terminal.appCall.refused": "refused {code}",
  "runs.terminal.appCall.failed": "failed {code}",
  "runs.terminal.appCall.unrecorded": {
    one: "{count} call not recorded one by one",
    other: "{count} calls not recorded one by one",
  },
  "runs.terminal.appCall.group": {
    one: "workspace {workspace}: {count} program call",
    other: "workspace {workspace}: {count} program calls",
  },
  "runs.terminal.appCall.problems": "{refused} refused, {failed} failed",
  "runs.terminal.appCall.duration": "{ms} ms",
  "runs.terminal.appCall.workspace": "workspace: {name} ({id}, binding {binding})",
  "runs.terminal.appCall.input": "input: {text}",
  "runs.terminal.appCall.result": "result: {text}",
  "runs.terminal.aclWithheld": "{tool} withheld by your access rules",
  "runs.terminal.teamRound": "{state}: round {n} of {max}",
  "runs.terminal.teamEnd": "reached {state}",
  "runs.terminal.teamLimited": "sent here by a used-up limit",
  "runs.terminal.teamStep.done": "done",
  "runs.terminal.teamStep.failed": "failed",
  "runs.terminal.teamStep.cancelled": "cancelled",
  "runs.terminal.teamStep.skipped": "skipped",
  "runs.terminal.teamStepLimited": "its limit is used up",
  "runs.terminal.reviewVerdict": "{verdict} (round {round})",
  "runs.terminal.reviewVerdict.approved": "approved",
  "runs.terminal.reviewVerdict.sent_back": "sent back with feedback",
  "runs.terminal.reviewVerdict.rejected": "rejected",
  "runs.terminal.reviewVerdict.expired": "expired, nobody ruled in time",
  "runs.terminal.reviewVerdict.released": "released, review was turned off",
  "runs.terminal.teamDecided": "◆ {state} decided {edge} → {next}",
  "runs.terminal.hook.rewroteInput": "rewrote the input",
  "runs.terminal.hook.rewroteOutput": "rewrote the output",
  "runs.terminal.hook.rewroteMessage": "rewrote the message",
  "runs.terminal.hook.addedContext": "added context",
  "runs.terminal.hook.addedContextWith": "added context: {context}",
  "runs.terminal.hook.held": "held for review",
  "runs.terminal.hook.unavailable": "unavailable",
  "runs.terminal.hook.unavailableFail": "unavailable (fail {mode})",
  "runs.terminal.hook.withReason": "{what}: {reason}",
  "runs.terminal.fileKept": "file kept",
  "runs.terminal.fileFrom": "from {origin}",
  // A file_stored event (RFC HS): a file the File tool wrote into a named volume.
  "runs.terminal.fileStored": "saved to volume {volume}: {path}",
  "runs.terminal.fileStored.keep": "kept from {from}",
  "runs.terminal.fileStored.copy": "copied from {from}",
  "runs.terminal.fileStored.render": "rendered from a document",
  "runs.terminal.fileStored.more": {
    one: "…and {count} more file copied to {folder} in volume {volume}",
    other: "…and {count} more files copied to {folder} in volume {volume}",
  },
  "runs.terminal.transcription": "transcription",
  "runs.terminal.transcription.stt": "speech-to-text",
  "runs.terminal.transcription.pages": { one: "{count} page", other: "{count} pages" },
  "runs.terminal.transcription.minutes": "{n} min",
  "runs.terminal.transcription.seconds": "{n} s",
  "runs.terminal.transcription.estimate": "estimate",
  "runs.terminal.transcription.unpriced": "unpriced",
  "runs.terminal.transcription.dryRun": " (dry run — an estimate, nothing was spent)",

  // InboxDownloadButton.
  "runs.inbox.download": "download",
  "runs.inbox.downloading": "downloading…",
  "runs.inbox.download.title": "Download this file from the run's inbox",

  // VolumeDownloadButton (a file_stored event's file, RFC HS).
  "runs.volume.download.title": "Download this file from the volume",
  "runs.volume.notAvailable": "not available to you",

  // ContextMethodBadge (lib/compactionMethod).
  "runs.ctxMethod.windowNote": "Automatic triggers fire only when the provider reports a context window.",
  "runs.ctxMethod.auto": "auto",
  "runs.ctxMethod.auto.detail":
    "context.mode auto: chosen when the run starts — recap on a local model or an interactive run, stateful otherwise.",
  "runs.ctxMethod.auto.interactive": "context.mode auto resolves to recap for an interactive run.",
  "runs.ctxMethod.auto.prefix": "auto → {label}",
  "runs.ctxMethod.stateful": "stateful",
  "runs.ctxMethod.stateful.evicts": "stateful · evicts at {pct}%",
  "runs.ctxMethod.stateful.detail": "Structured state replaces the history; there is no transcript to summarise.",
  "runs.ctxMethod.stateful.off": "State eviction is off (compaction.enabled: false).",
  "runs.ctxMethod.stateful.at":
    "When the prompt reaches {pct}% of the window, the least significant state entries are evicted.",
  "runs.ctxMethod.recap": "recap · auto at {pct}%",
  "runs.ctxMethod.recap.at":
    "Recaps when the prompt reaches {pct}% of the window: evicted reasoning — {reasoning}; keeps the last {keep} messages verbatim.",
  "runs.ctxMethod.recap.model": "Recap model: {model}.",
  "runs.ctxMethod.recap.harvest": "Evicted spans are banked for long-term memory.",
  "runs.ctxMethod.recap.noFallback": "No compaction fallback (compaction.enabled: false).",
  "runs.ctxMethod.recap.fallback":
    "Compaction is the fallback when a recap does not reclaim the window, at {pct}%:",
  "runs.ctxMethod.manual": "append · manual compact",
  "runs.ctxMethod.manual.detail":
    "Full history is sent every turn. Auto-compaction is off (compaction.enabled: false): use Compact to summarise; the run reports when its window is not being reclaimed.",
  "runs.ctxMethod.append": "append · auto-compact at {pct}%",
  "runs.ctxMethod.append.enabled":
    "Full history is sent every turn, and compacted when the prompt reaches {pct}% of the window.",
  "runs.ctxMethod.append.safetyNet":
    "Full history is sent every turn. When the prompt reaches {pct}% of the window it is compacted anyway — the runtime's safety net, on unless compaction.enabled is false.",
  "runs.ctxMethod.keeps":
    "A compaction keeps the last {keep} messages verbatim; the summary aims for ~{target}% of what it replaces.",
  "runs.ctxMethod.keepsFirst":
    "A compaction keeps the last {keep} messages verbatim and the first (the task); the summary aims for ~{target}% of what it replaces.",
  "runs.ctxMethod.summaryModel": "Summary model: {model}.",
  "runs.ctxMethod.memoryFlush": "Compacted spans are banked for long-term memory (memory flush on).",

  // AgentsView: the runs page.
  "runs.list.noUser": "Enter a {field} in the top bar to see runs.",
  "runs.list.title": "Runs",
  "runs.list.subtitle": "every run for {user}, child runs under the run that started them",
  "runs.list.help":
    "Select a run on the left to see its transcript, the memory and channels it used, and the questions it asked. Pick a status above the list to see other runs; running runs refresh every few seconds.",

  // AgentsTreePanel.
  "runs.tree.filter": "Show runs with this status",
  "runs.tree.count": { one: "{count} run", other: "{count} runs" },
  "runs.tree.empty": "no runs for {user}",
  "runs.tree.emptyStatus": "no {status} runs for {user}",

  // AgentsTree: a run row.
  "runs.row.on": "on {replica}",
  "runs.row.run": "run {id}",
  "runs.row.error": "error: {error}",
  "runs.row.collapse": "collapse",
  "runs.row.expand": "expand",
  "runs.row.interactive": "interactive",
  "runs.row.interactive.title":
    "Interactive session — parks for operator steering; re-attachable in the run terminal",
  "runs.row.resident": "resident",
  "runs.row.resident.title":
    "Resident sub-agent — a persistent interactive child driven via Agent open/send/close",
  "runs.row.waiting": { one: "waiting for {count} child", other: "waiting for {count} children" },
  "runs.row.waiting.title":
    "Ended its turn and waits for its background children; it takes its next turn when every one has ended",
  "runs.row.channel": "on a channel",
  "runs.row.channel.title": "Blocked on a channel subscribe",
  "runs.row.asking": "asking you",
  "runs.row.asking.title": "Waiting for a person to answer its question",
  "runs.row.errorFlag": "error",

  // Breadcrumbs and ViewToggle.
  "runs.crumbs.label": "agent hierarchy",
  "runs.crumbs.runs": "← runs",
  "runs.viewToggle.label": "agent detail view mode",
  "runs.viewToggle.panels": "panels",
  "runs.viewToggle.terminal": "terminal",

  // DraftPanel.
  "runs.draft.empty": "The prompt cannot be empty.",
  "runs.draft.title": "Draft — not started",
  "runs.draft.hint": "Nothing has run yet: it holds no slot and no budget until you start it.",
  "runs.draft.notPlain":
    "This draft's prompt is not plain text (several segments, images or untrusted blocks), so it is not editable here. Edit it through the API.",
  "runs.draft.settings": "runs with",
  "runs.draft.save": "Save prompt",
  "runs.draft.start": "Start",
  "runs.draft.start.dirty": "Save or undo your edit first",
  "runs.draft.discarding": "Discarding…",
  "runs.draft.confirmDiscard": "Confirm discard",
  "runs.draft.keep": "Keep it",
  "runs.draft.discard": "Discard",

  // CaptureDisabledBadge.
  "runs.capture.disabled": "Disabled until credentials are re-supplied: {keys}",
  "runs.capture.hint":
    "These literal credentials did not come with this version: a snapshot restore leaves them out, and so does a fork by anyone but the person who set them. Fork this definition with enabled: true and every listed key, as a user_credentials value or a user_credentials_from_env variable the operator has allowlisted and set.",

  // InterruptInbox.
  "runs.interrupts.title": "Interrupts",
  "runs.interrupts.subtitle": "questions runs are waiting on you to answer",
  "runs.interrupts.pending": { one: "{count} pending", other: "{count} pending" },
  "runs.interrupts.pendingFor": { one: "{count} pending for {user}", other: "{count} pending for {user}" },
  "runs.interrupts.list": "interrupt list",
  "runs.interrupts.pickUser": "pick a user in the top bar to see their pending interrupts",
  "runs.interrupts.nothing": "nothing pending for {user}",
  "runs.interrupts.tree": "Pending interrupts",
  "runs.interrupts.noQuestion": "(no question)",
  "runs.interrupts.askedBy.title": "{question} — asked by {who}",
  "runs.interrupts.expires.title": "expires {when}",
  "runs.interrupts.left": "{time} left",
  "runs.interrupts.openRun": "Open run",
  "runs.interrupts.openRun.title": "Open the run that asked",
  "runs.interrupts.meta.askedBy": "asked by",
  "runs.interrupts.meta.run": "run",
  "runs.interrupts.meta.asked": "asked",
  "runs.interrupts.meta.expires": "expires",
  "runs.interrupts.meta.kind": "kind",
  "runs.interrupts.asked": "{ago} ({date})",
  "runs.interrupts.expires": "in {time} ({date})",
  "runs.interrupts.yourAnswer": "your answer",
  "runs.interrupts.answered": "answered “{question}”: {answer}",
  "runs.interrupts.help":
    "A run that needs a person asks here and waits: answer it and the run carries on with your answer. The list refreshes every few seconds.",
} as const satisfies Catalog;
