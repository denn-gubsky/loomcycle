// The Ukrainian text of the Web UI, one file per area as the English (./en.ts).
// Terms follow the confirmed glossary, /loomcycle/docs/i18n-glossary in the
// loomcycle store.
import { shell } from "./uk/shell";
import { nav } from "./uk/nav";
import { runs } from "./uk/runs";
import { cost } from "./uk/cost";
import { access } from "./uk/access";
import { system } from "./uk/system";
import { agents } from "./uk/agents";
import { knowledge } from "./uk/knowledge";
import { channels } from "./uk/channels";
import { integrations } from "./uk/integrations";
import { integrationEdit } from "./uk/integrationEdit";

export const messages = { ...shell, ...nav, ...runs, ...cost, ...access, ...system, ...agents, ...knowledge, ...channels, ...integrations, ...integrationEdit };
