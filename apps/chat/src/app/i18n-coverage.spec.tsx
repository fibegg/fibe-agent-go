import { TreeNode } from './file-explorer/file-explorer-tree-node';
import { displayConversation } from './chat/display-conversation';
import { act, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { I18nProvider, setStoredLocale, translate, type TranslationKey } from './i18n';
import { LOCALES, TRANSLATIONS } from './i18n/locales';
import { DragDropOverlay } from './chat/drag-drop-overlay';
import { PanelResizeHandle } from './panel-resize-handle';
import { ChatErrorBanner } from './chat/chat-error-banner';
import { CHAT_STATES, isRetryableError } from './chat/chat-state';
import { formatRelativeTime } from './format-relative-time';
import { formatSessionDurationMs } from './agent-thinking-utils';
import { getTypeFilterLabel } from './activity-review-utils';

const invariantLabels = {
  'auth.tokenPlaceholder': 'sk-...',
  'diff.pr': 'PR',
  'fileEditor.gitStatus': 'Git: {status}',
};

describe('Chat translations', () => {
  afterEach(() => {
    localStorage.removeItem('chat-locale');
    delete window.__FIBE_BOOT_LOCALE__;
    document.documentElement.lang = '';
  });

  it.each(LOCALES)('has complete, nonempty %s messages with matching placeholders before fallback', locale => {
    const source = TRANSLATIONS.en;
    const table = TRANSLATIONS[locale];
    expect(Object.keys(table).sort()).toEqual(Object.keys(source).sort());
    const placeholders = (value: string) => (value.match(/\{\w+\}/g) ?? []).sort();
    const unchanged: Partial<Record<TranslationKey, string>> = {};
    for (const key of Object.keys(source) as TranslationKey[]) {
      const value = table[key];
      expect(value.trim(), key).not.toBe('');
      expect(placeholders(value), key).toEqual(placeholders(source[key]));
      if (value === source[key]) unchanged[key] = value;
    }
    if (locale !== 'en') expect(unchanged).toEqual(invariantLabels);
  });

  it('switches visible controls, accessible labels and client errors without changing retry classification', () => {
    setStoredLocale('en');
    const error = 'Another session is already active';
    render(
      <I18nProvider>
        <DragDropOverlay />
        <PanelResizeHandle side="left" onPointerDown={vi.fn()} />
        <ChatErrorBanner errorMessage={error} state={CHAT_STATES.ERROR} onRetry={vi.fn()} onDismiss={vi.fn()} />
      </I18nProvider>,
    );
    expect(screen.getByText('Drop files here')).toBeTruthy();
    expect(screen.getByLabelText('Resize left panel')).toBeTruthy();
    expect(screen.getByText(error)).toBeTruthy();
    act(() => setStoredLocale('uk'));
    expect(screen.getByText('Перетягніть файли сюди')).toBeTruthy();
    expect(screen.getByLabelText('Змінити ширину лівої панелі')).toBeTruthy();
    expect(screen.getByText('Інший сеанс уже активний')).toBeTruthy();
    expect(screen.queryByText(error)).toBeNull();
    expect(isRetryableError(error)).toBe(false);
    expect(screen.queryByRole('button', { name: translate('common.retry') })).toBeNull();
  });

  it('localizes reserved conversation labels without changing custom titles or wire data', () => {
    const t = (key: TranslationKey) => translate(key, {}, 'uk');
    const meta = { id: 'default', title: 'Default', createdAt: '', lastMessageAt: '' };
    expect(displayConversation(meta, t).title).toBe('Основна');
    expect(meta.title).toBe('Default');
    expect(displayConversation({ ...meta, id: 'inbox', title: 'INBOX' }, t).title).toBe('ВХІДНІ');
    expect(displayConversation({ ...meta, id: 'custom' }, t).title).toBe('Default');
    const empty = { ...meta, title: 'New chat', id: 'new', messageCount: 0 };
    expect(displayConversation(empty, t).title).toBe('Нова розмова');
    expect(displayConversation({ ...empty, messageCount: 3 }, t).title).toBe('New chat');
  });

  it('translates the Git status inside both sighted and accessible labels', () => {
    setStoredLocale('uk');
    render(
      <I18nProvider>
        <TreeNode
          entry={{ path: 'example.md', name: 'example.md', type: 'file', gitStatus: 'modified' }}
          depth={0} isExpanded={false} isSelected={false} isDirty={false}
          animType={undefined} onToggle={vi.fn()}
        />
      </I18nProvider>,
    );
    expect(screen.getByTitle('Git: змінено')).toBe(screen.getByLabelText('Git: змінено'));
    expect(screen.queryByTitle('Git: modified')).toBeNull();
  });

  it('localizes direct activity helpers and preserves literal interpolation values', () => {
    setStoredLocale('uk');
    const now = Date.UTC(2026, 3, 5);
    expect(formatRelativeTime(new Date(now - 3000), now)).toBe('щойно');
    expect(formatRelativeTime(new Date(now - 5000), now)).toBe('5 с тому');
    expect(formatRelativeTime(new Date(now - 120000), now)).toBe('2 хв тому');
    expect(formatRelativeTime(new Date(now - 3600000), now)).toBe('1 год тому');
    expect(formatSessionDurationMs(3723000)).toBe('1 год 2 хв 3 с');
    expect(getTypeFilterLabel('reasoning')).toBe('Міркування');
    expect(getTypeFilterLabel('tool_call')).toBe('Команда');
    expect(translate('chat.uploadFailed', { file: 'a{file}$&.txt' })).toBe('Не вдалося завантажити файл a{file}$&.txt');
  });
});

describe('embedded model preview', () => {
  it('translates the actual viewer controls, lighting presets and progress without changing the sandbox policy', async () => {
    const { default: template } = await import('./chat/ModelPreview.html?raw');
    const { modelPage } = await import('./chat/model-page');
    const page = modelPage(template, 'uk');
    expect(page.includes('lang="uk"')).toBe(true);
    expect(page.includes('aria-label="Інтерактивна 3D-модель"')).toBe(true);
    expect(page.includes('Зберегти як відео')).toBe(true);
    expect(page.includes('"Тепле"')).toBe(true);
    expect(page.includes('"Експорт "')).toBe(true);
    expect(page.includes('Завантаження 3D-моделі…')).toBe(true);
    expect(page.includes('3D preview unavailable')).toBe(false);
    expect(page.includes('__FIBE_MODEL__')).toBe(false);
    expect(page.match(/<meta http-equiv="Content-Security-Policy"[^>]+>/)?.[0])
      .toEqual(template.match(/<meta http-equiv="Content-Security-Policy"[^>]+>/)?.[0]);
    expect(modelPage(template, 'en') === template.replace('__FIBE_MODEL__', '')).toBe(true);
  });
});
