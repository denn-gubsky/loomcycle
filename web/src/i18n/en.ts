import type { Catalog } from "@loomcycle/i18n/catalog";
import { shell } from "./en/shell";
import { nav } from "./en/nav";
import { agents } from "./en/agents";

// The Web UI's own English (RFC HQ step 2), one file per area as the pages are
// translated (P7 the shell and the nav; P8 one area per PR). Every key is under
// the namespace "web": a full key reads "web.shell.authenticating".
//
// The shell's keys are typed (useWebT checks them at compile time); the nav's
// are derived from the menu tables and looked up with t.dynamic.
export const NAMESPACE = "web";

export const sections = { shell, nav, agents } as const;

export const en: Catalog = { ...shell, ...nav, ...agents };

/** Keys a translation may leave identical to the English (see the glossary's
 *  "Keep in English"). */
export const SAME_AS_ENGLISH: readonly string[] = [
  // agents: identifiers and a version mark, the same in every language.
  "agents.event.id",
  "agents.teams.rowTitle",
  "agents.schedules.mark.yaml",
  "agents.scheduleForm.credentialsJson",
];
