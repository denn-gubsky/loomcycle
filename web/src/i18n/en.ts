import type { Catalog } from "@loomcycle/i18n/catalog";
import { shell } from "./en/shell";
import { nav } from "./en/nav";
import { runs } from "./en/runs";
import { cost } from "./en/cost";
import { access } from "./en/access";
import { system } from "./en/system";
import { agents } from "./en/agents";
import { knowledge } from "./en/knowledge";
import { channels } from "./en/channels";
import { integrations } from "./en/integrations";
import { integrationEdit } from "./en/integrationEdit";

// The Web UI's own English (RFC HQ step 2), one file per area as the pages are
// translated (P7 the shell and the nav; P8 one area per PR). Every key is under
// the namespace "web": a full key reads "web.shell.authenticating".
//
// The shell's keys are typed (useWebT checks them at compile time); the nav's
// are derived from the menu tables and looked up with t.dynamic.
export const NAMESPACE = "web";

export const sections = { shell, nav, runs, cost, access, system, agents, knowledge, channels, integrations, integrationEdit } as const;

export const en: Catalog = { ...shell, ...nav, ...runs, ...cost, ...access, ...system, ...agents, ...knowledge, ...channels, ...integrations, ...integrationEdit };

/** Keys a translation may leave identical to the English (see the glossary's
 *  "Keep in English"). */
export const SAME_AS_ENGLISH: readonly string[] = [
  // Context modes, named as the config spells them (context.mode).
  "runs.ctxMethod.auto",
  "runs.ctxMethod.auto.prefix",
  "runs.ctxMethod.stateful",
  // agents: identifiers and a version mark, the same in every language.
  "agents.event.id",
  "agents.teams.rowTitle",
  "agents.schedules.mark.yaml",
  "agents.scheduleForm.credentialsJson",
  // channels: the yaml section (named as the file format), an id and a field key.
  "channels.section.yaml",
  "channels.workspace.id",
  "channels.await.wait",
  // A channel name is an ASCII identifier (the server allows [A-Za-z0-9_-] only).
  "channels.modal.namePlaceholder",
];
