// Block Kit rendering of the core's cards. Text goes in `markdown` blocks,
// which take standard Markdown, so the agent's question needs no conversion
// to Slack's mrkdwn. Each button's value is its short id; the bridge looks the
// action up in the conversation that drew the card.

import { VERB, type CanonicalCard, type CardButton } from "@loomcycle/bridge-core";

import { CARD_BLOCK_ID, ACTION_ID_PREFIX } from "./inbound.js";
import type { ChannelType } from "./identity.js";
import { escapeMrkdwn, neutralise } from "./text.js";

export type Block = Record<string, unknown>;

export interface RenderedCard {
  /** The notification and accessibility fallback, as mrkdwn. */
  text: string;
  blocks: Block[];
}

/** Button labels are capped at 75 characters by Block Kit. */
export const MAX_BUTTON_LABEL = 75;
/** Slack caps all markdown blocks of one message at 12,000 characters together;
 *  the question and its context get a share each, well clear of it. The
 *  context holds up to 20 numbered options of up to 200 characters each
 *  (RFC HG), so it gets the larger share. */
export const MAX_QUESTION_CHARS = 3000;
export const MAX_CONTEXT_CHARS = 6000;

function clip(s: string, max: number): string {
  return s.length <= max ? s : `${s.slice(0, max - 1)}…`;
}

function md(text: string): Block {
  return { type: "markdown", text: neutralise(text) };
}

/** isRecommended reports whether the agent recommends this option strongly
 *  (RFC IQ). Slack has one style that fits ("danger" reads as a warning), so
 *  a lesser level shows only in the card's numbered text. The band is read as
 *  an unknown: the published bridge-core this package may be installed with
 *  does not type it yet. */
function isRecommended(b: CardButton): boolean {
  return (b as { emphasis?: unknown }).emphasis === "strong";
}

function button(b: CardButton): Block {
  const style = b.action.verb === VERB.approve || isRecommended(b) ? { style: "primary" } : {};
  return {
    type: "button",
    action_id: `${ACTION_ID_PREFIX}${b.id}`,
    value: b.id,
    text: { type: "plain_text", text: neutralise(clip(b.label, MAX_BUTTON_LABEL)), emoji: false },
    ...style,
  };
}

/** A free-text question's "send" button carries no answer; Slack messages
 *  have no text field to send, so the person replies in the conversation
 *  instead and the core takes the owner's reply as the answer. */
function isSendButton(b: CardButton): boolean {
  return b.action.verb === VERB.answer && !b.action.answer;
}

export function renderCard(card: CanonicalCard, channelType: ChannelType): RenderedCard {
  if (card.kind === "result") {
    return { text: escapeMrkdwn(clip(card.message, 300)), blocks: [md(card.message)] };
  }
  const actions = (buttons: CardButton[]): Block => ({
    type: "actions",
    block_id: CARD_BLOCK_ID[channelType],
    elements: buttons.map(button),
  });

  if (card.kind === "review") {
    const title =
      card.round && card.round > 1 ? `The revised answer (round ${card.round}) is ready for review.` : "The answer is ready for review.";
    return { text: title, blocks: [md(`**${title}**`), actions(card.buttons)] };
  }

  const question = clip(card.question.trim() || "The agent has a question.", MAX_QUESTION_CHARS);
  const blocks: Block[] = [md(question)];
  // The context lists every option numbered (bridge-core, RFC HG), so a long
  // option shows whole there though its button is cut short.
  if (card.context?.trim()) blocks.push(md(clip(card.context.trim(), MAX_CONTEXT_CHARS)));
  const buttons = card.buttons.filter((b) => !isSendButton(b));
  if (card.options.length === 0) {
    const where = channelType === "im" ? "Reply with your answer" : "Reply in this thread with your answer";
    blocks.push(md(`_${where}, or decline._`));
  }
  blocks.push(actions(buttons));
  return { text: escapeMrkdwn(clip(question, 300)), blocks };
}
