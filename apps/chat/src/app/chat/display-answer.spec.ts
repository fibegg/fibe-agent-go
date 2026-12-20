import { describe, expect, it } from 'vitest';
import { assistantReplyText, parseDisplayAnswer } from './display-answer';

const answer = (text: string, a2uiMessages: unknown[] = []) =>
  JSON.stringify({ version: 2, text, a2uiMessages });

describe('parseDisplayAnswer', () => {
  it('reads the generative chat display answer stored as the reply text', () => {
    expect(parseDisplayAnswer(answer('\n\nNo Playgrounds are running.'))).toEqual({
      version: 2,
      text: '\n\nNo Playgrounds are running.',
      a2uiMessages: [],
    });
  });

  it('allows whitespace around the JSON and version 1 answers', () => {
    const reply = `\n  ${JSON.stringify({ version: 1, text: 'Ready.', a2uiMessages: [] })}\n`;
    expect(parseDisplayAnswer(reply)?.text).toBe('Ready.');
  });

  it('keeps the A2UI messages without rendering them', () => {
    const surface = { version: 'v1.0', createSurface: { surfaceId: 'main', components: [] } };
    expect(parseDisplayAnswer(answer('See the table.', [surface]))).toEqual({
      version: 2,
      text: 'See the table.',
      a2uiMessages: [surface],
    });
  });

  it.each([
    ['plain text', 'Hello there'],
    ['an empty reply', ''],
    ['JSON without a2uiMessages', JSON.stringify({ version: 2, text: 'x' })],
    ['a string version', JSON.stringify({ version: '2', text: 'x', a2uiMessages: [] })],
    ['a missing version', JSON.stringify({ text: 'x', a2uiMessages: [] })],
    ['non-string text', JSON.stringify({ version: 2, text: { md: 'x' }, a2uiMessages: [] })],
    ['an object a2uiMessages', JSON.stringify({ version: 2, text: 'x', a2uiMessages: {} })],
    ['a JSON array', JSON.stringify([{ version: 2, text: 'x', a2uiMessages: [] }])],
    ['other JSON', '{"status":"ok"}'],
    ['invalid JSON', '{ not json }'],
    ['an unfinished display answer', '{"version":2,"text":"Partial'],
    ['text before the JSON', `Here it is: ${answer('x')}`],
    ['text after the JSON', `${answer('x')}\nDone.`],
    ['a fenced JSON block', `\`\`\`json\n${answer('x')}\n\`\`\``],
  ])('ignores %s', (_name, reply) => {
    expect(parseDisplayAnswer(reply)).toBeNull();
    expect(assistantReplyText(reply)).toBe(reply);
  });
});

describe('assistantReplyText', () => {
  it('returns the display answer text as written, markers included', () => {
    expect(assistantReplyText(answer('[MODE:DIALOG]\n**Done.**'))).toBe('[MODE:DIALOG]\n**Done.**');
  });
});
