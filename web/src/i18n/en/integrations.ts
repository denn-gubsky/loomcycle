import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the Integrations page (RFC HQ P9a): pages/IntegrationsView.tsx and
// pages/integrations/* (the family overview, an integration's detail pane and
// how each family's definition is drawn). The edit modal's English is in
// ./integrationEdit.ts.
//
// Some plurals repeat one form under `one` and `other` ("1 versions"): that is
// the English this page has always shown; the translations agree with the
// number.
export const integrations = {
  "integrations.title": "Integrations",
  "integrations.count": { one: "{count} integration", other: "{count} integrations" },
  "integrations.reload": "Reload the integrations",
  "integrations.listLabel": "integration list",
  "integrations.filterPlaceholder": "filter by name…",
  "integrations.filterLabel": "Filter integrations by name",
  "integrations.familyCount": "{count} {family}",
  "integrations.rowTitleActive": {
    one: "{name} — {count} version, v{latest} latest",
    other: "{name} — {count} versions, v{latest} latest",
  },
  "integrations.rowTitleNoActive": {
    one: "{name} — {count} version, none active",
    other: "{name} — {count} versions, none active",
  },
  "integrations.versionCount": { one: "{count} versions", other: "{count} versions" },
  "integrations.noActive": "no active",
  "integrations.noMatch": "nothing matches the filter",
  "integrations.intro":
    "What connects this runtime to the outside world. Select a family on the left to see what it is and to create one, or an integration to see its definition and versions.",
  "integrations.loadFailed": "Failed to load integrations: {error}",
  "integrations.confirmRetire": "Retire {name} v{version}? It stays in the versions but stops being active.",
  "integrations.retireFailed": "Retire failed: {error}",

  // The five families (pages/integrations/model.ts).
  "integrations.family.webhooks": "webhooks",
  "integrations.family.webhooks.about":
    "Inbound HTTP endpoints: each verified delivery starts a run, publishes to a channel, or wakes a team.",
  "integrations.family.webhooks.new": "+ New Webhook",
  "integrations.family.a2a-server-cards": "A2A server cards",
  "integrations.family.a2a-server-cards.about":
    "What this runtime exposes to A2A peers: the agents it serves and how callers authenticate.",
  "integrations.family.a2a-server-cards.new": "+ New A2A Server Card",
  "integrations.family.a2a-agents": "A2A agents",
  "integrations.family.a2a-agents.about": "Remote A2A peers agents here can call, with their card, endpoint and credentials.",
  "integrations.family.a2a-agents.new": "+ New A2A Agent",
  "integrations.family.memory-backends": "memory backends",
  "integrations.family.memory-backends.about":
    "Pluggable memory backends: where the Memory tool keeps and recalls memories when not in the runtime's own store.",
  "integrations.family.memory-backends.new": "+ New Memory Backend",
  "integrations.family.document-sources": "document sources",
  "integrations.family.document-sources.about": "Remote document stores, registered by name, whose documents agents can read.",
  "integrations.family.document-sources.new": "+ New Document Source",

  // FamilyOverview: the pane when a family's section is selected.
  "integrations.overview.none": "None declared yet. Create one here, with the {tool} tool ({route}), or in loomcycle.yaml.",
  "integrations.overview.some": {
    one: "{count} declared. Select one on the left to see its definition and versions.",
    other: "{count} declared. Select one on the left to see its definition and versions.",
  },

  // IntegrationDetail: one integration's pane.
  "integrations.detail.editTitle": "Fork v{version} into a new version (it is promoted unless you say otherwise)",
  "integrations.detail.edit": "Edit v{version}",
  "integrations.detail.retireTitle": "Retire v{version}: it stays in the versions but stops being active",
  "integrations.detail.retire": "Retire",
  "integrations.detail.loadFailed": "Failed to load the versions: {error}",
  "integrations.detail.loading": "loading…",
  "integrations.detail.noVersions": "No versions are visible for this name.",
  "integrations.detail.active": "active",
  "integrations.detail.retired": "retired",
  "integrations.detail.notActive": "not the active version",
  "integrations.detail.noneActive": "no version is active",
  "integrations.detail.tenant": "tenant {tenant}",
  "integrations.detail.created": "created",
  "integrations.detail.createdBy": "created by",
  "integrations.detail.forkedFrom": "forked from",
  "integrations.detail.definition": "definition",
  "integrations.detail.versions": "versions {count}",
  "integrations.detail.versionsLabel": "Versions",
  "integrations.detail.fromYaml": "from yaml",
  "integrations.detail.rollBack": "To roll back, open an older version and Edit it with “Promote immediately”.",

  // How a family's definition is drawn (pages/integrations/renderers.tsx). The
  // definition's own field keys stay as written.
  "integrations.def.description": "description",
  "integrations.def.events": "events",
  "integrations.def.filters": "filters",
  "integrations.def.capabilities": "capabilities",
  "integrations.def.ownShapes": "{key} (own)",
  "integrations.def.providerDefault": "(provider default)",
  "integrations.def.hooks": "{key} hooks",
  "integrations.def.unnamed": "(unnamed)",
  "integrations.def.required": "{id} (required)",
  "integrations.def.deliveries": "deliveries",
  "integrations.def.deliveriesUnread": "could not be read",
  "integrations.def.deliveriesAll": "deliveries (all replicas, up to 30 s behind)",
  "integrations.def.deliveriesLast": "deliveries last written",
  "integrations.def.delivery.accepted": "accepted {count}",
  "integrations.def.delivery.duplicate": "duplicate {count}",
  "integrations.def.delivery.ping": "ping {count}",
  "integrations.def.delivery.ignored": "ignored {count}",
  "integrations.def.delivery.filtered": "filtered {count}",
  "integrations.def.delivery.refused": "refused: {why} {count}",
  "integrations.def.delivery.other": "other: {why} {count}",
} as const satisfies Catalog;
