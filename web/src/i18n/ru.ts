// The Russian text of the Web UI, one file per area as the English (./en.ts).
// Terms follow the confirmed glossary, /loomcycle/docs/i18n-glossary in the
// loomcycle store.
import { shell } from "./ru/shell";
import { nav } from "./ru/nav";
import { runs } from "./ru/runs";
import { cost } from "./ru/cost";
import { access } from "./ru/access";
import { system } from "./ru/system";
import { agents } from "./ru/agents";
import { knowledge } from "./ru/knowledge";
import { channels } from "./ru/channels";
import { integrations } from "./ru/integrations";
import { integrationEdit } from "./ru/integrationEdit";

export const messages = { ...shell, ...nav, ...runs, ...cost, ...access, ...system, ...agents, ...knowledge, ...channels, ...integrations, ...integrationEdit };
