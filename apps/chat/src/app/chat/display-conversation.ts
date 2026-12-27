import type { I18nContextValue } from '../i18n';
import type { ConversationMeta } from './use-conversations';

// Localize reserved titles in the pickers only. The API and auto-title logic
// still use the original strings, and named conversations retain their titles.
export function displayConversation(conversation: ConversationMeta, t: I18nContextValue['t']): ConversationMeta {
  const { id, title, messageCount } = conversation;
  if (id === 'default' && title === 'Default') return { ...conversation, title: t('conversation.defaultTitle') };
  if (id === 'inbox' && title === 'INBOX') return { ...conversation, title: t('conversation.inboxTitle') };
  if (!messageCount && title === 'New chat') return { ...conversation, title: t('conversation.newChat') };
  return conversation;
}
