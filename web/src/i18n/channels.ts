// The Channels page's translator (RFC HQ P9b): the page, its right pane, its
// forms and the create / edit modal. A component calls `const t = useChannelsT();`.
//
// englishChannelsT is the same translator bound to English, outside React:
// pages/channels/sections.ts takes one and defaults to it, so its unit tests
// read the same English.
import { buildState, makeT, useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { channels } from "./en/channels";

export type ChannelsT = TFunction<typeof channels>;

export function useChannelsT(): ChannelsT {
  return useT(NAMESPACE, channels);
}

export const englishChannelsT: ChannelsT = makeT(buildState({}), NAMESPACE, channels);
