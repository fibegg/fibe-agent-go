import { createRef } from 'react';
import { describe, it, expect, vi } from 'vitest';
import {
  render,
  renderHook,
  screen,
  act,
  fireEvent,
  waitFor,
} from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { apiRequest } from '../api-url';
import {
  MessageList,
  type ChatMessage,
  type MessageListHandle,
  type ConversationResetSeparator,
} from './message-list';
import { useLocalTts } from './use-local-tts';
import { useChatInitialData } from './use-chat-initial-data';
import { linkedReply, unlinkedReply } from './reply-link.fixtures';

vi.mock('../api-url', () => ({
  apiRequest: vi.fn(),
  buildApiUrl: (path: string) => path,
  getAuthTokenForRequest: () => 'tok',
}));

vi.mock('../avatar-config-context', () => ({
  useAvatarConfig: vi.fn().mockReturnValue({
    userAvatarUrl: undefined,
    assistantAvatarUrl: undefined,
  }),
}));

vi.mock('../file-explorer/prism-loader', () => ({
  highlightCodeElement: vi.fn(),
}));

// Pretext.js measures canvas glyphs: JSDOM has no canvas implementation.
// Return deterministic fixed heights so virtualizer and streaming-bubble tests
// are stable and do not depend on the real layout engine.
vi.mock('./pretext-height', () => ({
  estimateMessageHeight: vi.fn().mockReturnValue(120),
  estimateStreamingHeight: vi.fn().mockReturnValue(160),
  computeTightBubbleWidth: vi.fn().mockReturnValue(200),
  clearPretextCache: vi.fn(),
  getPretextCacheSize: vi.fn().mockReturnValue(0),
  onPretextFontsReady: vi.fn().mockReturnValue(() => undefined),
}));

vi.mock('./use-local-tts', () => ({
  useLocalTts: vi.fn().mockReturnValue({
    stop: vi.fn(),
    speak: vi.fn().mockResolvedValue(undefined),
  }),
}));

describe('MessageList', () => {
  it.each([
    ['default', '/api/messages'],
    ['thread-123', '/api/conversations/thread-123/messages'],
  ])('renders and caches %s history with or without requestId', async (conversationId, path) => {
    const userMessage = {
      id: 'user-before-reply',
      role: 'user',
      body: 'Show the result.',
      created_at: '2026-12-11T11:59:58.000Z',
    };
    const withoutLink = [userMessage, unlinkedReply];
    const withLink = [userMessage, linkedReply];
    const consoleError = vi.spyOn(console, 'error');
    let response: ChatMessage[] = withoutLink;

    try {
      await vi.mocked(apiRequest).withImplementation(async (requestPath) => {
        if (requestPath === path && !response.length) return new Response(null, { status: 503 });
        return Response.json(requestPath === path ? response : []);
      }, async () => {
        const { result } = renderHook(() => useChatInitialData(true, conversationId), {
          wrapper: ({ children }) => (
            <MemoryRouter>
              {children}
            </MemoryRouter>
          ),
        });
        await waitFor(() => expect(result.current.messages).toEqual(withoutLink));
        expect(apiRequest).toHaveBeenCalledWith(path);
        const ref = createRef<MessageListHandle>();
        const { container, rerender } = render(
          <MessageList ref={ref} messages={result.current.messages} streamingText="" isStreaming={false} />,
        );
        const visibleText = container.textContent;
        expect(screen.getByText(userMessage.body)).toBeTruthy();
        expect(screen.getByText(linkedReply.body)).toBeTruthy();

        response = withLink;
        await act(() => result.current.loadMessages());
        expect(result.current.messages).toEqual(withLink);
        rerender(
          <MessageList ref={ref} messages={result.current.messages} streamingText="" isStreaming={false} />,
        );
        expect(container.textContent).toBe(visibleText);
        expect(container.innerHTML).not.toContain(linkedReply.requestId);
        expect(
          Array.from(container.querySelectorAll('[data-message-id]'), (row) => row.getAttribute('data-message-id')),
        ).toEqual([userMessage.id, linkedReply.id]);

        const reply = container.querySelector<HTMLElement>(`[data-message-id="${linkedReply.id}"]`)!;
        // jsdom has no scrollIntoView. Wait for the scheduled frame before cleanup.
        const scrollIntoView = vi.fn();
        reply.scrollIntoView = scrollIntoView;
        act(() => {
          expect(ref.current?.scrollToMessage({ messageId: linkedReply.id })).toBe(true);
        });
        expect(reply.className).toContain('ring-ring');
        await waitFor(() => expect(scrollIntoView).toHaveBeenCalledWith({ block: 'center', behavior: 'smooth' }));

        response = [];
        await act(() => result.current.loadMessages());
        expect(result.current.messagesLoadError).toBe(true);
        expect(result.current.messages).toEqual(withLink);
        expect(consoleError).not.toHaveBeenCalled();
      });
    } finally {
      consoleError.mockRestore();
    }
  });

  it('renders without error when messages is empty and not streaming', () => {
    render(<MessageList messages={[]} streamingText="" isStreaming={false} />);
    expect(screen.queryByText(/\d{1,2}:\d{2} (AM|PM)/)).toBeFalsy();
  });

  it('renders user message with body and timestamp', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'Hello',
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByText('Hello')).toBeTruthy();
    expect(screen.getByText(/\d{1,2}:\d{2} (AM|PM)/)).toBeTruthy();
  });

  it('keeps user message markdown on bubble foreground colors', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'Readable text',
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const markdownBody = container.querySelector('.chat-user-markdown-body');
    expect(markdownBody).toBeTruthy();
    expect(markdownBody?.className).toContain('text-user-bubble-foreground');
    expect(markdownBody?.className).not.toContain('prose');
    expect(markdownBody?.className).not.toContain('dark:prose-invert');
  });

  it('renders assistant message with body and timestamp', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: 'Hi there',
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByText('Hi there')).toBeTruthy();
    expect(screen.getByText(/\d{1,2}:\d{2} (AM|PM)/)).toBeTruthy();
  });

  it('shows announced work modes as icons instead of marker text', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: '[MODE]Brownfield[/MODE]\n\nPolished the popup.',
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    render(
      <MessageList
        messages={messages}
        streamingText={'[MODE:DIALOG]\nHere is how'}
        isStreaming
      />,
    );
    expect(screen.getByText('Polished the popup.')).toBeTruthy();
    expect(screen.getByText('Here is how')).toBeTruthy();
    expect(screen.queryByText(/\[\/?MODE/)).toBeNull();
    expect(screen.getByRole('img', { name: 'Mode: Brownfield' })).toBeTruthy();
    expect(screen.getByRole('img', { name: 'Mode: Dialog' })).toBeTruthy();
  });

  describe('generative chat display answers', () => {
    const answer = (text: string, a2uiMessages: unknown[] = []) =>
      JSON.stringify({ version: 2, text, a2uiMessages });

    it('renders the saved structured value as JSON code without interpreting its contents as Markdown', () => {
      const structuredOutput = { count: 3, label: '**ready**' };
      const { container } = render(
        <MessageList
          messages={[{
            id: 'structured-assistant',
            role: 'assistant',
            body: 'Unused wire text',
            structuredOutput,
            created_at: '2025-03-11T17:01:00.000Z',
          }]}
          streamingText=""
          isStreaming={false}
        />,
      );

      expect(container.querySelector('pre > code')?.textContent).toBe(JSON.stringify(structuredOutput, null, 2));
      expect(container.querySelector('strong')).toBeNull();
      expect(screen.queryByText('Unused wire text')).toBeNull();
    });

    it('renders the answer text as markdown instead of the JSON', () => {
      const { container } = render(
        <MessageList
          messages={[
            {
              id: 'a1',
              role: 'assistant',
              body: answer('\n\nNo Playgrounds are **running**.'),
              created_at: '2025-03-11T17:01:00.000Z',
            },
          ]}
          streamingText=""
          isStreaming={false}
        />,
      );
      expect(container.querySelector('strong')?.textContent).toBe('running');
      expect(container.textContent).toContain('No Playgrounds are running.');
      expect(container.textContent).not.toMatch(/a2uiMessages|"version"/);
    });

    it('shows only the text when the answer carries an A2UI surface', () => {
      const surface = {
        version: 'v1.0',
        createSurface: { surfaceId: 'main', components: [{ id: 'root', component: 'Column' }] },
      };
      const { container } = render(
        <MessageList
          messages={[
            {
              role: 'assistant',
              body: answer('Two Playgrounds are running.', [surface]),
              created_at: '2025-03-11T17:01:00.000Z',
            },
          ]}
          streamingText=""
          isStreaming={false}
        />,
      );
      expect(screen.getByText('Two Playgrounds are running.')).toBeTruthy();
      expect(container.textContent).not.toMatch(/createSurface|surfaceId|Column/);
    });

    it('strips announced work-mode markers from the answer text', () => {
      render(
        <MessageList
          messages={[
            {
              role: 'assistant',
              body: answer('[MODE:BROWNFIELD]\nPolished the popup.'),
              created_at: '2025-03-11T17:01:00.000Z',
            },
          ]}
          streamingText=""
          isStreaming={false}
        />,
      );
      expect(screen.getByText('Polished the popup.')).toBeTruthy();
      expect(screen.queryByText(/\[MODE/)).toBeNull();
      expect(screen.getByRole('img', { name: 'Mode: Brownfield' })).toBeTruthy();
    });

    it('renders other JSON replies unchanged', () => {
      const body = '{"version":2,"text":"Not a display answer"}';
      render(
        <MessageList
          messages={[
            { role: 'assistant', body, created_at: '2025-03-11T17:01:00.000Z' },
          ]}
          streamingText=""
          isStreaming={false}
        />,
      );
      expect(screen.getByText(body)).toBeTruthy();
    });

    it('renders the final streamed display answer as its text', () => {
      const { container } = render(
        <MessageList
          messages={[]}
          streamingText={answer('[MODE:DIALOG]\nHere is how it works.')}
          isStreaming
        />,
      );
      expect(screen.getByText('Here is how it works.')).toBeTruthy();
      expect(screen.getByRole('img', { name: 'Mode: Dialog' })).toBeTruthy();
      expect(container.textContent).not.toMatch(/a2uiMessages|"version"|\[MODE/);
    });

    it('reads the answer text aloud', async () => {
      render(
        <MessageList
          messages={[
            {
              id: 'a1',
              role: 'assistant',
              body: answer('[MODE:DIALOG]\nAll set.'),
              created_at: '2025-03-11T17:01:00.000Z',
            },
          ]}
          streamingText=""
          isStreaming={false}
        />,
      );
      const { speak } = vi.mocked(useLocalTts)();
      fireEvent.click(screen.getByRole('button', { name: 'Read aloud' }));
      await waitFor(() => {
        expect(speak).toHaveBeenCalledWith('All set.');
        expect(screen.getByRole('button', { name: 'Read aloud' })).toBeTruthy();
      });
    });
  });

  it('does not render Activity section in assistant message when story is present', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: 'Done.',
        created_at: '2025-03-11T17:01:00.000Z',
        story: [
          {
            id: '1',
            type: 'tool_call',
            message: 'Ran Bash',
            timestamp: '2025-03-11T17:00:59.000Z',
            command: 'ls',
          },
        ],
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByText('Done.')).toBeTruthy();
    expect(screen.queryByText('Activity')).toBeNull();
  });

  it.each([
    { isStreaming: false, streamingText: '' },
    { isStreaming: true, streamingText: 'Streaming reply' },
    { isStreaming: true, streamingText: '' },
  ])('keeps assistant rows flat with %j', ({ isStreaming, streamingText }) => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: 'Reply',
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList
        messages={messages}
        streamingText={streamingText}
        isStreaming={isStreaming}
      />,
    );
    expect(screen.getByText('Reply')).toBeTruthy();
    expect(container.querySelector('.bg-card, .lucide-bot')).toBeNull();
  });

  it('renders multiple messages in order', () => {
    const messages: ChatMessage[] = [
      { role: 'user', body: 'First', created_at: '2025-03-11T12:00:00.000Z' },
      {
        role: 'assistant',
        body: 'Second',
        created_at: '2025-03-11T12:01:00.000Z',
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByText('First')).toBeTruthy();
    expect(screen.getByText('Second')).toBeTruthy();
  });

  it('shows original attachment filenames on chips and downloads, with legacy fallback', () => {
    render(<MessageList messages={[{ role: 'user', body: '', created_at: '2026-11-14T12:00:00Z',
      attachmentFilenames: ['opaque.pdf', 'legacy.txt'],
      attachments: [{ storedFilename: 'opaque.pdf', originalFilename: 'Annual report.pdf', mediaType: 'application/pdf', size: 12, kind: 'document' }],
    }]} streamingText="" isStreaming={false} />);
    const link = screen.getByRole('link', { name: 'Annual report.pdf' });
    expect(link.getAttribute('download')).toBe('Annual report.pdf');
    expect(link.getAttribute('href')).toContain('opaque.pdf');
    expect(screen.getByRole('link', { name: 'legacy.txt' })).toBeTruthy();
  });

  it('displays saved assistant images and download links without requiring structured output', () => {
    render(<MessageList messages={[{role:'assistant', body:'Done', created_at:'2026-12-18T12:00:00Z',
      attachments:[{kind:'image', storedFilename:'123.png', originalFilename:'view.png', caption:'Side view'},
        {kind:'document', storedFilename:'456.pdf', originalFilename:'report.pdf'}]}]} streamingText="" isStreaming={false} />);
    expect(screen.getByAltText('Side view').getAttribute('src')).toContain('123.png');
    expect(screen.getByText('report.pdf').getAttribute('download')).toBe('report.pdf');
  });

  it('keeps GLB export downloads in a sandbox and uses a safe model name', async () => {
    vi.mocked(apiRequest).mockResolvedValueOnce(new Response(new Uint8Array([1])));
    render(<MessageList messages={[{role:'assistant', body:'', created_at:'2026-12-18T12:00:00Z',
      attachments:[{kind:'document', storedFilename:'123.glb', originalFilename:'Side view.GLB', mediaType:'model/gltf-binary'}]}]}
      streamingText="" isStreaming={false} />);
    const frame = await screen.findByTitle('Side view.GLB');
    expect(frame.getAttribute('sandbox')).toBe('allow-scripts allow-downloads');
    expect(frame.getAttribute('name')).toBe('Side view');
    expect(frame.getAttribute('srcdoc')).toContain('Save as picture');
    expect(frame.getAttribute('srcdoc')).not.toContain('__FIBE_MODEL__');
  });

  it.each([
    ['MODEL/GLTF-BINARY', 'model.bin'],
    ['application/octet-stream', 'Model.GLB'],
  ])('recognizes model attachments by normalized media type or display name (%s)', async (mediaType, originalFilename) => {
    vi.mocked(apiRequest).mockResolvedValueOnce(new Response(new Uint8Array([1])));
    render(<MessageList messages={[{role: 'assistant', body: '', created_at: '2026-12-18T12:00:00Z',
      attachments: [{kind: 'document', storedFilename: 'opaque', originalFilename, mediaType}]}]}
      streamingText="" isStreaming={false} />);
    const frame = await screen.findByTitle(originalFilename);
    expect(frame.tagName).toBe('IFRAME');
    expect(frame.getAttribute('sandbox')).toBe('allow-scripts allow-downloads');
  });

  it('renders user message with imageUrls', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'Look at this',
        created_at: '2025-03-11T17:00:00.000Z',
        imageUrls: ['test.png', 'test2.jpg'],
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const images = container.querySelectorAll('img');
    expect(images.length).toBe(2);
    expect(images[0]?.getAttribute('src')).toContain('test.png');
    expect(images[0]?.getAttribute('src')).toContain('token=tok');
  });

  it('renders queued status for user message', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'Q',
        created_at: '2025-03-11T17:00:00.000Z',
        queued: true,
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByText('Queued')).toBeTruthy();
  });

  it('renders next-turn status for queued steer fallback', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'guide next',
        created_at: '2025-03-11T17:00:00.000Z',
        queued: true,
        queueStatus: 'next',
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByText('Next')).toBeTruthy();
    expect(screen.queryByText('Queued')).toBeNull();
  });

  it('renders token usage and model for assistant message', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: 'A',
        created_at: '2025-03-11T17:00:00.000Z',
        usage: { inputTokens: 1000, outputTokens: 2500 },
        model: 'gemini-2.5',
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByText(/1k in \/ 2\.5k out/i)).toBeTruthy();
    expect(screen.getByText('gemini-2.5')).toBeTruthy();
  });

  it('keeps the custom user avatar on larger screens and omits the assistant avatar', async () => {
    const { useAvatarConfig } = await import('../avatar-config-context');
    vi.mocked(useAvatarConfig).mockReturnValue({
      userAvatarUrl: 'https://example.com/user.png',
      assistantAvatarUrl: 'https://example.com/bot.png',
    });
    const messages: ChatMessage[] = [
      { role: 'user', body: 'U', created_at: '2025-03-11T17:00:00.000Z' },
      { role: 'assistant', body: 'A', created_at: '2025-03-11T17:01:00.000Z' },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const userImg = container.querySelector(
      'img[src="https://example.com/user.png"]',
    );
    const botImg = container.querySelector(
      'img[src="https://example.com/bot.png"]',
    );
    expect(userImg?.closest('.hidden.sm\\:block')).toBeTruthy();
    expect(botImg).toBeNull();

    vi.mocked(useAvatarConfig).mockReturnValue({
      userAvatarUrl: undefined,
      assistantAvatarUrl: undefined,
    });
  });

  it('uses full width class when bothSidebarsCollapsed is true', () => {
    const messages: ChatMessage[] = [
      { role: 'user', body: 'U', created_at: '2025-03-11T17:00:00.000Z' },
    ];
    const { container } = render(
      <MessageList
        messages={messages}
        streamingText=""
        isStreaming={false}
        bothSidebarsCollapsed={true}
      />,
    );
    expect(container.querySelector('.max-w-full')).toBeTruthy();
  });

  it('shows thinking state when streaming with empty text', () => {
    render(<MessageList messages={[]} streamingText="" isStreaming={true} />);
    const dots = document.querySelectorAll('.animate-thinking-bounce');
    expect(dots.length).toBeGreaterThanOrEqual(1);
  });

  it('renders streaming markdown when streamingText is set', () => {
    render(
      <MessageList
        messages={[]}
        streamingText="**Bold** text"
        isStreaming={true}
      />,
    );
    expect(screen.getByText(/Bold/)).toBeTruthy();
    expect(screen.getByText(/text/)).toBeTruthy();
  });

  it('uses the 80-character throttle only while the streaming width is unchanged', async () => {
    const { estimateStreamingHeight } = await import('./pretext-height');
    const estimate = vi.mocked(estimateStreamingHeight);
    estimate.mockClear();
    const scroll = document.createElement('div');
    const child = document.createElement('div');
    scroll.appendChild(child);
    let width = 300;
    Object.defineProperty(child,'clientWidth',{ get: () => width });
    const scrollRef = { current: scroll };
    const list = (n: number) => (
      <MessageList messages={[]} streamingText={'a'.repeat(n)} isStreaming scrollRef={scrollRef} />
    );
    const { rerender } = render(list(100));
    expect(estimate).toHaveBeenLastCalledWith('a'.repeat(100), 300);
    estimate.mockClear();
    rerender(list(179));
    expect(estimate).not.toHaveBeenCalled();
    width = 700;
    rerender(list(179));
    expect(estimate).toHaveBeenLastCalledWith('a'.repeat(179), 700);
    estimate.mockClear();
    rerender(list(258));
    expect(estimate).not.toHaveBeenCalled();
    rerender(list(259));
    expect(estimate).toHaveBeenLastCalledWith('a'.repeat(259), 700);
  });

  it('applies min-height style to streaming bubble when streamingText is non-empty', () => {
    const { container } = render(
      <MessageList
        messages={[]}
        streamingText="Streaming response tokens accumulating here"
        isStreaming={true}
      />,
    );
    const bubbles = container.querySelectorAll('[style*="min-height"]');
    expect(bubbles.length).toBeGreaterThan(0);
  });

  it('does not apply min-height style to streaming bubble when streamingText is empty', () => {
    const { container } = render(
      <MessageList messages={[]} streamingText="" isStreaming={true} />,
    );
    const bubbles = container.querySelectorAll('[style*="min-height"]');
    expect(bubbles.length).toBe(0);
  });

  it('applies tight max-width inline style to short plain user message bubble', () => {
    const messages: ChatMessage[] = [
      { role: 'user', body: 'Yes', created_at: '2025-03-11T17:00:00.000Z' },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const bubble = container.querySelector('[style*="max-width"]');
    expect(bubble).toBeTruthy();
  });

  it('does not apply tight max-width to user message containing a code block', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: '```ts\nconst x = 1\n```',
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    // Code-block messages bypass tight bubble: no inline max-width style expected
    const styledBubble = container.querySelector('[style*="max-width"]');
    expect(styledBubble).toBeNull();
  });

  it('does not apply tight max-width to user message with images', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'Look at this',
        created_at: '2025-03-11T17:00:00.000Z',
        imageUrls: ['photo.png'],
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const styledBubble = container.querySelector('[style*="max-width"]');
    expect(styledBubble).toBeNull();
  });

  it('does not apply tight max-width to assistant messages', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: 'Sure!',
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const styledBubble = container.querySelector('[style*="max-width"]');
    expect(styledBubble).toBeNull();
  });

  it('renders user message body as markdown', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'Use **bold** and `code`',
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const strong = container.querySelector('strong');
    expect(strong?.textContent).toBe('bold');
    const code = container.querySelector('code');
    expect(code?.textContent).toBe('code');
  });

  it('renders user message fenced code block as pre with language-ts code element', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: "```ts\n// One more line at the start :D\nfunction test() {\n  console.log('hello world');\n}\n```",
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const pre = container.querySelector('pre');
    expect(pre).toBeTruthy();
    const code = container.querySelector('code.language-typescript');
    expect(code).toBeTruthy();
    expect(code?.textContent?.trim()).toBe(
      "// One more line at the start :D\nfunction test() {\n  console.log('hello world');\n}",
    );
  });

  it('wraps raw HTML pre from marked into pre code for Prism', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: "<pre>function test() { console.log('hello world'); }</pre>",
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    const blockCode = container.querySelector('pre > code.language-none');
    expect(blockCode).toBeTruthy();
    expect(blockCode?.textContent).toContain('function test()');
  });

  it('renders user fenced code block without language as pre code', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: '```\nhello\n```',
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(container.querySelector('pre > code')).toBeTruthy();
  });

  it('renders minified single-line user TypeScript as a typescript code block', () => {
    const body =
      "import type { LoggerService } from '@nestjs/common';const LOG_LEVELS = ['error', 'warn'] as const;type LogLevel = (typeof LOG_LEVELS)[number];";
    const messages: ChatMessage[] = [
      { role: 'user', body, created_at: '2025-03-11T17:00:00.000Z' },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(
      container.querySelector('pre code.language-typescript'),
    ).toBeTruthy();
  });

  it('sets data-code-lang on user message pre when rendering a code block', async () => {
    const body = '```ts\nconst x = 1\n```';
    const messages: ChatMessage[] = [
      { role: 'user', body, created_at: '2025-03-11T17:00:00.000Z' },
    ];
    const { container } = render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    await waitFor(() => {
      expect(
        container
          .querySelector('pre[data-code-lang]')
          ?.getAttribute('data-code-lang'),
      ).toBe('TypeScript');
    });
  });

  it('renders user message with @path as badge showing path display name', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'Check @apps/chat/readme.md please',
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByText('readme.md')).toBeTruthy();
    const mentionChip = screen.getByTitle('apps/chat/readme.md');
    expect(mentionChip).toBeTruthy();
    expect(mentionChip.className).toContain('text-user-bubble-foreground');
    expect(mentionChip.className).not.toContain('text-primary');
  });

  it('renders multiple @mentions as separate badges', () => {
    const messages: ChatMessage[] = [
      {
        role: 'user',
        body: 'Compare @examples and @test-100kb.scss',
        created_at: '2025-03-11T17:00:00.000Z',
      },
    ];
    render(
      <MessageList messages={messages} streamingText="" isStreaming={false} />,
    );
    expect(screen.getByTitle('examples')).toBeTruthy();
    expect(screen.getByTitle('test-100kb.scss')).toBeTruthy();
    expect(screen.getByText('examples')).toBeTruthy();
    expect(screen.getByText('test-100kb.scss')).toBeTruthy();
  });

  it('exposes scrollToBottom via ref', () => {
    const ref = createRef<MessageListHandle | null>();
    const messages: ChatMessage[] = [
      { role: 'user', body: 'Hi', created_at: '2025-03-11T12:00:00.000Z' },
    ];
    render(
      <MessageList
        ref={ref}
        messages={messages}
        streamingText=""
        isStreaming={false}
      />,
    );
    expect(ref.current).not.toBeNull();
    expect(typeof (ref.current as MessageListHandle).scrollToBottom).toBe(
      'function',
    );
  });

  it('scrollToBottom can be called with no args without throwing', () => {
    const ref = createRef<MessageListHandle | null>();
    const messages: ChatMessage[] = [
      { role: 'user', body: 'Hi', created_at: '2025-03-11T12:00:00.000Z' },
    ];
    render(
      <MessageList
        ref={ref}
        messages={messages}
        streamingText=""
        isStreaming={false}
      />,
    );
    act(() => {
      const handle = ref.current;
      if (handle) handle.scrollToBottom();
    });
  });

  it('scrollToBottom can be called with behavior without throwing', () => {
    const ref = createRef<MessageListHandle | null>();
    const messages: ChatMessage[] = [
      { role: 'user', body: 'Hi', created_at: '2025-03-11T12:00:00.000Z' },
    ];
    render(
      <MessageList
        ref={ref}
        messages={messages}
        streamingText=""
        isStreaming={false}
      />,
    );
    act(() => {
      const handle = ref.current;
      if (handle) handle.scrollToBottom('smooth');
    });
  });

  it('focuses exact message id before timestamp fallback', async () => {
    const ref = createRef<MessageListHandle | null>();
    const scrollIntoView = vi.fn();
    Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', {
      configurable: true,
      value: scrollIntoView,
    });
    const messages: ChatMessage[] = [
      {
        id: 'older',
        role: 'assistant',
        body: 'Older',
        created_at: '2025-03-11T12:00:00.000Z',
      },
      {
        id: 'target',
        role: 'assistant',
        body: 'Target',
        created_at: '2025-03-11T12:05:00.000Z',
      },
    ];
    const { container } = render(
      <MessageList
        ref={ref}
        messages={messages}
        streamingText=""
        isStreaming={false}
      />,
    );

    act(() => {
      const handle = ref.current;
      if (handle) {
        handle.scrollToMessage({
          messageId: 'target',
          timestamp: '2025-03-11T12:00:00.000Z',
        });
      }
    });

    await waitFor(() => {
      const target = container.querySelector('[data-message-id="target"]');
      expect(target?.className).toContain('ring-ring');
    });
  });

  const NO_OUTPUT_BODY =
    'Process completed successfully but returned no output.';

  it('does not render Retry when assistant message body does not match noOutputBody', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: 'Some reply',
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    render(
      <MessageList
        messages={messages}
        streamingText=""
        isStreaming={false}
        noOutputBody={NO_OUTPUT_BODY}
        onRetry={vi.fn()}
      />,
    );
    expect(screen.queryByRole('button', { name: /retry/i })).toBeNull();
  });

  it('does not render Retry when noOutputBody is not provided', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: NO_OUTPUT_BODY,
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    render(
      <MessageList
        messages={messages}
        streamingText=""
        isStreaming={false}
        onRetry={vi.fn()}
      />,
    );
    expect(screen.queryByRole('button', { name: /retry/i })).toBeNull();
  });

  it('does not render Retry when onRetry is not provided', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: NO_OUTPUT_BODY,
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    render(
      <MessageList
        messages={messages}
        streamingText=""
        isStreaming={false}
        noOutputBody={NO_OUTPUT_BODY}
      />,
    );
    expect(screen.queryByRole('button', { name: /retry/i })).toBeNull();
  });

  it('renders Retry button when assistant message body matches noOutputBody and onRetry is provided', () => {
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: NO_OUTPUT_BODY,
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    render(
      <MessageList
        messages={messages}
        streamingText=""
        isStreaming={false}
        noOutputBody={NO_OUTPUT_BODY}
        onRetry={vi.fn()}
      />,
    );
    expect(screen.getByRole('button', { name: /retry/i })).toBeTruthy();
  });

  it('calls onRetry when Retry button is clicked', () => {
    const onRetry = vi.fn();
    const messages: ChatMessage[] = [
      {
        role: 'assistant',
        body: NO_OUTPUT_BODY,
        created_at: '2025-03-11T17:01:00.000Z',
      },
    ];
    render(
      <MessageList
        messages={messages}
        streamingText=""
        isStreaming={false}
        noOutputBody={NO_OUTPUT_BODY}
        onRetry={onRetry}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /retry/i }));
    expect(onRetry).toHaveBeenCalledTimes(1);
  });

  describe('copy raw message', () => {
    let writeText: ReturnType<typeof vi.fn>;

    beforeEach(() => {
      writeText = vi.fn().mockResolvedValue(undefined);
      Object.defineProperty(globalThis.navigator, 'clipboard', {
        value: { writeText },
        configurable: true,
        writable: true,
      });
    });

    it('writes user message body to the clipboard when copy is clicked', async () => {
      const body = 'Hello **raw**';
      const messages: ChatMessage[] = [
        { role: 'user', body, created_at: '2025-03-11T17:00:00.000Z' },
      ];
      render(
        <MessageList
          messages={messages}
          streamingText=""
          isStreaming={false}
        />,
      );
      fireEvent.click(
        screen.getByRole('button', { name: /Copy raw user message/i }),
      );
      await waitFor(() => {
        expect(writeText).toHaveBeenCalledWith(body);
      });
    });

    it('writes assistant message body to the clipboard when copy is clicked', async () => {
      const body = 'Reply with `code`';
      const messages: ChatMessage[] = [
        { role: 'assistant', body, created_at: '2025-03-11T17:01:00.000Z' },
      ];
      render(
        <MessageList
          messages={messages}
          streamingText=""
          isStreaming={false}
        />,
      );
      fireEvent.click(
        screen.getByRole('button', { name: /Copy raw assistant message/i }),
      );
      await waitFor(() => {
        expect(writeText).toHaveBeenCalledWith(body);
      });
    });

    it('does not render a copy control for a user message with an empty body', () => {
      const messages: ChatMessage[] = [
        { role: 'user', body: '', created_at: '2025-03-11T17:00:00.000Z' },
      ];
      render(
        <MessageList
          messages={messages}
          streamingText=""
          isStreaming={false}
        />,
      );
      expect(
        screen.queryByRole('button', { name: /Copy raw user message/i }),
      ).toBeNull();
    });

    it('copies the text of a display answer instead of its JSON', async () => {
      const text = '[MODE:DIALOG]\nNo Playgrounds are **running**.';
      render(
        <MessageList
          messages={[
            {
              role: 'assistant',
              body: JSON.stringify({ version: 2, text, a2uiMessages: [] }),
              created_at: '2025-03-11T17:01:00.000Z',
            },
          ]}
          streamingText=""
          isStreaming={false}
        />,
      );
      fireEvent.click(
        screen.getByRole('button', { name: /Copy raw assistant message/i }),
      );
      await waitFor(() => {
        expect(writeText).toHaveBeenCalledWith(text);
      });
    });

    it('copies the text of a streamed display answer', async () => {
      render(
        <MessageList
          messages={[]}
          streamingText={JSON.stringify({ version: 2, text: 'Ready.', a2uiMessages: [] })}
          isStreaming={true}
        />,
      );
      fireEvent.click(
        screen.getByRole('button', { name: /Copy raw assistant message/i }),
      );
      await waitFor(() => {
        expect(writeText).toHaveBeenCalledWith('Ready.');
      });
    });

    it('writes streaming text to the clipboard when copy is clicked', async () => {
      const streamingText = 'Partial **markdown**';
      render(
        <MessageList
          messages={[]}
          streamingText={streamingText}
          isStreaming={true}
        />,
      );
      fireEvent.click(
        screen.getByRole('button', { name: /Copy raw assistant message/i }),
      );
      await waitFor(() => {
        expect(writeText).toHaveBeenCalledWith(streamingText);
      });
    });
  });

  describe('ConversationResetSeparator', () => {
    function sep(ts: string): ConversationResetSeparator {
      return { kind: 'reset_separator', resetAt: ts };
    }

    it('renders the reset separator with timestamp text', () => {
      const separator = sep('2025-03-11T17:00:00.000Z');
      render(
        <MessageList
          messages={[separator]}
          streamingText=""
          isStreaming={false}
        />,
      );
      expect(screen.getByRole('separator')).toBeTruthy();
      expect(screen.getByRole('separator').getAttribute('aria-label')).toMatch(
        /Conversation reset on/i,
      );
    });

    it('renders separator between normal messages', () => {
      const separator = sep('2025-03-11T12:00:00.000Z');
      const messages = [
        {
          role: 'user',
          body: 'Before',
          created_at: '2025-03-11T11:00:00.000Z',
        } as ChatMessage,
        separator,
        {
          role: 'assistant',
          body: 'After',
          created_at: '2025-03-11T13:00:00.000Z',
        } as ChatMessage,
      ];
      render(
        <MessageList
          messages={messages}
          streamingText=""
          isStreaming={false}
        />,
      );
      expect(screen.getByText('Before')).toBeTruthy();
      expect(screen.getByText('After')).toBeTruthy();
      expect(screen.getByRole('separator')).toBeTruthy();
    });

    it('renders separator-only list without throwing', () => {
      const messages = [sep('2025-01-01T00:00:00.000Z')];
      expect(() =>
        render(
          <MessageList
            messages={messages}
            streamingText=""
            isStreaming={false}
          />,
        ),
      ).not.toThrow();
    });
  });
});
