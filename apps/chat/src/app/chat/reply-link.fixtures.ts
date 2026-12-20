// Saved assistant row and runtime config examples in contracts/mobile-client.md.
export const linkedReply = {
  id: 'a1111111-1111-4111-8111-111111111111',
  role: 'assistant',
  body: 'Here is the result.',
  created_at: '2026-12-11T12:00:00.000Z',
  model: 'openai-codex',
  requestId: '11111111-1111-4111-8111-111111111111',
};

const { requestId: _requestId, ...unlinkedReply } = linkedReply;
export { unlinkedReply };

export const olderRuntimeConfig = {
  userAvatarUrl: null,
  userAvatarBase64: null,
  assistantAvatarUrl: null,
  assistantAvatarBase64: null,
  agentProvider: 'openai-codex',
  agentProviderLabel: 'Codex',
  simplicate: false,
  lockChatModel: false,
  structuredOutput: false,
};

export const replyLinkRuntimeConfig = {
  ...olderRuntimeConfig,
  requestReplyLink: true,
};
