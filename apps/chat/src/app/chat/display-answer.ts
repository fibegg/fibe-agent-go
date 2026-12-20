/**
 * The generative chat of the Fibe Agents iPhone app asks the Agent for a display answer
 * `{ version, text, a2uiMessages }` (see `contracts/generative-chat`), and the reply text of such a
 * turn is that object as JSON. This chat has no A2UI renderer, so it shows the answer's Markdown
 * `text`, which the contract keeps complete as the readable fallback.
 */
export interface DisplayAnswer {
  version: number;
  text: string;
  a2uiMessages: unknown[];
}

/** The display answer a whole reply consists of (surrounding whitespace allowed), otherwise null. */
export function parseDisplayAnswer(reply: string): DisplayAnswer | null {
  const json = reply.trim();
  if (!json.startsWith('{') || !json.endsWith('}')) return null;
  try {
    return readDisplayAnswer(JSON.parse(json));
  } catch {
    return null;
  }
}

function readDisplayAnswer(value: unknown): DisplayAnswer | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null;
  const { version, text, a2uiMessages } = value as Record<string, unknown>;
  if (
    typeof version !== 'number' ||
    typeof text !== 'string' ||
    !Array.isArray(a2uiMessages)
  ) {
    return null;
  }
  return { version, text, a2uiMessages };
}

export function formatAssistantReply(reply: string, structuredOutput?: unknown) {
  if (structuredOutput === undefined) {
    return { text: parseDisplayAnswer(reply)?.text ?? reply, isJson: false };
  }
  const displayAnswer = readDisplayAnswer(structuredOutput);
  return displayAnswer
    ? { text: displayAnswer.text, isJson: false }
    : { text: JSON.stringify(structuredOutput, null, 2) ?? reply, isJson: true };
}

export function assistantReplyText(reply: string, structuredOutput?: unknown): string {
  return formatAssistantReply(reply, structuredOutput).text;
}
