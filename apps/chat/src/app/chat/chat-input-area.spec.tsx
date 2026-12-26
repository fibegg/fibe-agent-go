import { describe, it, expect, vi } from 'vitest';
import { render, screen, fireEvent } from '@testing-library/react';
import { apiRequest } from '../api-url';
import { ChatLayout } from '../pages/chat-layout';
import { ChatInputArea } from './chat-input-area';
import { CHAT_STATES } from './chat-state';
import { DragDropOverlay } from './drag-drop-overlay';
import { MAX_PENDING_TOTAL, useChatAttachments } from './use-chat-attachments';

vi.mock('../api-url', () => ({ apiRequest: vi.fn() }));

vi.mock('./mention-input', () => ({
  MentionInput: ({
    value,
    onChange,
    placeholder,
    disabled,
    onKeyDown,
    onPaste,
  }: {
    value: string;
    onChange: (v: string) => void;
    placeholder?: string;
    disabled?: boolean;
    onKeyDown?: (e: React.KeyboardEvent) => void;
    onPaste?: (e: React.ClipboardEvent) => void;
  }) => (
    <textarea
      data-testid="mention-input"
      value={value}
      placeholder={placeholder}
      disabled={disabled}
      onChange={(e) => onChange(e.target.value)}
      onKeyDown={onKeyDown}
      onPaste={onPaste}
    />
  ),
}));

vi.mock('./file-mention-dropdown', () => ({
  FileMentionDropdown: () => null,
}));

vi.mock('../file-icon', () => ({
  FileIcon: () => <span data-testid="file-icon" />,
}));

const BASE_PROPS = {
  state: CHAT_STATES.AUTHENTICATED,
  inputValue: '',
  onInputChange: vi.fn(),
  onCursorChange: vi.fn(),
  onKeyDown: vi.fn(),
  onPaste: vi.fn(),
  placeholder: 'Type a message...',
  chatInputRef: { current: null },
  mentionOpen: false,
  atMentionQuery: '',
  playgroundEntries: [],
  onMentionSelect: vi.fn(),
  onMentionClose: vi.fn(),
  pendingImages: [],
  pendingAttachments: [],
  pendingVoice: null,
  voiceRecorder: {
    isSupported: false,
    isRecording: false,
    recordingTimeSec: 0,
    liveText: '',
    error: null,
  },
  voiceUploadError: null,
  attachmentUploadError: null,
  onRemovePendingImage: vi.fn(),
  onRemovePendingAttachment: vi.fn(),
  onRemovePendingVoice: vi.fn(),
  onFileChange: vi.fn(),
  onSend: vi.fn(),
  onRequestInputFocus: vi.fn(),
  onInterrupt: vi.fn(),
  onVoiceToggle: vi.fn(),
  maxPendingTotal: 5,
};

function Composer({ conversationId }: { conversationId: string }) {
  const attachments = useChatAttachments({ isAuthenticated: true, conversationId });
  return (
    <ChatLayout
      isDragOver={attachments.isDragOver}
      onDragEnter={attachments.handleDragEnter}
      onDragLeave={attachments.handleDragLeave}
      onDrop={attachments.handleDrop}
      dragOverlay={<DragDropOverlay />}
    >
      <ChatInputArea {...BASE_PROPS} {...attachments} emptyThread maxPendingTotal={MAX_PENDING_TOTAL} />
    </ChatLayout>
  );
}

describe('ChatInputArea', () => {
  it('balances nested drags even after a drop and a late leave', () => {
    render(<Composer conversationId="first" />);
    const root = screen.getByRole('main');
    const drag = { dataTransfer: { types: ['Files'], files: [] } };
    fireEvent.dragEnter(root, drag);
    fireEvent.drop(root, drag);
    expect(screen.queryByText('Drop files here')).toBeNull();
    fireEvent.dragLeave(root, drag);
    fireEvent.dragEnter(root, drag);
    fireEvent.dragLeave(root, drag);
    expect(screen.queryByText('Drop files here')).toBeNull();
    fireEvent.dragEnter(root, drag);
    fireEvent.dragEnter(screen.getByRole('textbox'), drag);
    fireEvent.dragLeave(root, drag);
    expect(screen.getByText('Drop files here')).toBeTruthy();
    fireEvent.dragLeave(root, drag);
    expect(screen.queryByText('Drop files here')).toBeNull();
  });

  it('clears drag depth and upload errors when changing conversations on the same page', async () => {
    vi.mocked(apiRequest).mockResolvedValueOnce({ ok: false } as Response);
    const { rerender } = render(<Composer conversationId="first" />);
    const root = screen.getByRole('main');
    const drag = { dataTransfer: { types: ['Files'], files: [new File(['a'], 'first.txt')] } };
    fireEvent.drop(root, drag);
    expect((await screen.findByRole('alert')).textContent).toContain('Could not upload first.txt');
    expect(screen.queryByRole('heading')).toBeNull();
    fireEvent.dragEnter(root, drag);
    fireEvent.dragEnter(root, drag);
    expect(screen.getByText('Drop files here')).toBeTruthy();
    rerender(<Composer conversationId="second" />);
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByText('Drop files here')).toBeNull();
    expect(screen.getByRole('heading')).toBeTruthy();
    fireEvent.dragEnter(root, drag);
    fireEvent.dragLeave(root, drag);
    expect(screen.queryByText('Drop files here')).toBeNull();
    rerender(<Composer conversationId="first" />);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('shows the next current upload error after a recording alert is dismissed', () => {
    const props = {
      ...BASE_PROPS,
      emptyThread: true,
      voiceRecorder: { ...BASE_PROPS.voiceRecorder, error: 'Recording stopped' },
      voiceUploadError: 'Voice failed',
      attachmentUploadError: 'File failed',
    };
    const { rerender } = render(<ChatInputArea {...props} />);
    const alert = screen.getByRole('alert');
    expect(alert.textContent).toBe('Recording stopped');
    fireEvent.click(screen.getByRole('button', { name: /close/i }));
    expect(screen.getByRole('alert').textContent).toBe('Voice failed');
    rerender(<ChatInputArea {...props} voiceUploadError={null} />);
    expect(screen.getByRole('alert').textContent).toBe('File failed');
    expect(screen.queryByRole('heading')).toBeNull();
    rerender(<ChatInputArea {...props} voiceUploadError={null} attachmentUploadError={null} />);
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.getByRole('heading')).toBeTruthy();
  });

  it('renders the mention input with placeholder', () => {
    render(<ChatInputArea {...BASE_PROPS} />);
    expect(screen.getByPlaceholderText('Type a message...')).toBeTruthy();
  });

  it('keeps the active draft mounted across working and idle toolbar changes', () => {
    const modelMenu = <button type="button">Model and effort</button>;
    const props = { ...BASE_PROPS, modelMenu, inputValue: 'Keep my draft' };
    const { rerender } = render(<ChatInputArea {...props} />);
    const editor = screen.getByRole('textbox') as HTMLTextAreaElement;
    editor.focus();
    editor.setSelectionRange(2, 6);
    rerender(
      <ChatInputArea {...props} state={CHAT_STATES.AWAITING_RESPONSE} />,
    );
    expect(screen.getByRole('textbox')).toBe(editor);
    expect(document.activeElement).toBe(editor);
    expect([editor.selectionStart, editor.selectionEnd]).toEqual([2, 6]);
    expect(
      screen.getByRole('button', { name: 'Model and effort' }),
    ).toBeTruthy();
    expect(screen.getByRole('button', { name: /queue message/i })).toBeTruthy();
    expect(screen.getByRole('button', { name: /stop/i })).toBeTruthy();
    rerender(<ChatInputArea {...props} state={CHAT_STATES.UNAUTHENTICATED} />);
    expect(
      screen.queryByRole('button', { name: 'Model and effort' }),
    ).toBeNull();
  });

  it('keeps the editor and remaining files when a failed upload is removed', () => {
    const file = { filename: 'queued.json', name: 'invoice-details.json' };
    const image = { filename: 'diagram.png', url: 'blob:diagram' };
    const remove = vi.fn();
    const props = {
      ...BASE_PROPS,
      emptyThread: true,
      inputValue: 'Review these',
    };
    const { rerender } = render(<ChatInputArea {...props} />);
    const editor = screen.getByRole('textbox');
    expect(screen.getByRole('heading')).toBeTruthy();
    rerender(
      <ChatInputArea
        {...props}
        pendingImages={[image]}
        pendingAttachments={[file]}
        onRemovePendingAttachment={remove}
        attachmentUploadError="Could not upload invoice-details.json"
      />,
    );
    expect(screen.queryByRole('heading')).toBeNull();
    expect(screen.getByRole('alert').textContent).toContain(file.name);
    fireEvent.click(screen.getByRole('button', { name: 'Remove attachment' }));
    expect(remove).toHaveBeenCalledWith(0);
    rerender(<ChatInputArea {...props} pendingImages={[image]} />);
    expect(screen.getByRole('textbox')).toBe(editor);
    expect(screen.getByDisplayValue('Review these')).toBe(editor);
    expect(screen.getByAltText(image.filename)).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('paints the bottom safe-area shell with the PWA theme surface', () => {
    const { container } = render(<ChatInputArea {...BASE_PROPS} />);
    const shell = container.firstElementChild as HTMLElement | null;
    expect(shell?.className).toContain('bg-[var(--pwa-safe-area-bg)]');
    expect(shell?.className).not.toContain('bg-card/30');
  });

  it('renders Send button when state is AUTHENTICATED', () => {
    render(<ChatInputArea {...BASE_PROPS} />);
    expect(screen.getByRole('button', { name: /send/i })).toBeTruthy();
  });

  it('calls onSend when Send button is clicked', () => {
    const onSend = vi.fn();
    render(<ChatInputArea {...BASE_PROPS} onSend={onSend} />);
    fireEvent.click(screen.getByRole('button', { name: /send/i }));
    expect(onSend).toHaveBeenCalled();
  });

  it('shows Attach files button', () => {
    render(<ChatInputArea {...BASE_PROPS} />);
    expect(screen.getByRole('button', { name: /attach files/i })).toBeTruthy();
  });

  it('Attach files button is disabled when not AUTHENTICATED', () => {
    render(
      <ChatInputArea {...BASE_PROPS} state={CHAT_STATES.UNAUTHENTICATED} />,
    );
    const attachBtn = screen.getByRole('button', { name: /attach files/i });
    expect(attachBtn.getAttribute('disabled')).not.toBeNull();
  });

  it('Attach files button steps aside while the agent works', () => {
    render(
      <ChatInputArea {...BASE_PROPS} state={CHAT_STATES.AWAITING_RESPONSE} />,
    );
    expect(screen.queryByRole('button', { name: /attach files/i })).toBeNull();
  });

  it('shows Stop and Queue buttons when AWAITING_RESPONSE without redundant status row', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        state={CHAT_STATES.AWAITING_RESPONSE}
        inputValue="hello"
        workingElapsedMs={65_000}
      />,
    );
    expect(screen.getByRole('button', { name: /stop/i })).toBeTruthy();
    expect(screen.getByRole('button', { name: /queue message/i })).toBeTruthy();
    expect(screen.getByRole('button', { name: /steer message/i })).toBeTruthy();
    expect(screen.queryByText('Agent is working')).toBeNull();
  });

  it('keeps one slim composer while working: only Stop until there is text to send', () => {
    const { container } = render(
      <ChatInputArea
        {...BASE_PROPS}
        state={CHAT_STATES.AWAITING_RESPONSE}
        workingElapsedMs={5_000}
      />,
    );
    expect(screen.getByRole('button', { name: /stop/i })).toBeTruthy();
    expect(screen.queryByRole('button', { name: /queue message/i })).toBeNull();
    expect(screen.queryByRole('button', { name: /steer message/i })).toBeNull();
    expect(screen.queryByRole('button', { name: /attach files/i })).toBeNull();
    expect(screen.queryByRole('button', { name: /voice input/i })).toBeNull();
    expect(container.querySelectorAll('[data-working="true"]')).toHaveLength(1);
    expect(screen.queryByText('Agent is working')).toBeNull();
  });

  it('calls onInterrupt when Stop button is clicked', () => {
    const onInterrupt = vi.fn();
    render(
      <ChatInputArea
        {...BASE_PROPS}
        state={CHAT_STATES.AWAITING_RESPONSE}
        onInterrupt={onInterrupt}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /stop/i }));
    expect(onInterrupt).toHaveBeenCalled();
  });

  it('shows pending image thumbnails', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        pendingImages={[
          { url: 'data:image/png;base64,abc', filename: 'test.png' },
        ]}
      />,
    );
    expect(screen.getByRole('button', { name: /remove image/i })).toBeTruthy();
  });

  it('calls onRemovePendingImage when image remove button clicked', () => {
    const onRemovePendingImage = vi.fn();
    render(
      <ChatInputArea
        {...BASE_PROPS}
        pendingImages={[
          { url: 'data:image/png;base64,abc', filename: 'test.png' },
        ]}
        onRemovePendingImage={onRemovePendingImage}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /remove image/i }));
    expect(onRemovePendingImage).toHaveBeenCalledWith(0);
  });

  it('shows pending attachment names', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        pendingAttachments={[{ filename: 'server-file.txt', name: 'file.txt' }]}
      />,
    );
    expect(screen.getByTitle('file.txt')).toBeTruthy();
  });

  it('calls onRemovePendingAttachment when attachment remove button clicked', () => {
    const onRemovePendingAttachment = vi.fn();
    render(
      <ChatInputArea
        {...BASE_PROPS}
        pendingAttachments={[{ filename: 'srv.txt', name: 'doc.txt' }]}
        onRemovePendingAttachment={onRemovePendingAttachment}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /remove attachment/i }));
    expect(onRemovePendingAttachment).toHaveBeenCalledWith(0);
  });

  it('shows pending voice audio player', () => {
    const { container } = render(
      <ChatInputArea
        {...BASE_PROPS}
        pendingVoice="data:audio/webm;base64,abc"
      />,
    );
    expect(container.querySelector('audio')).toBeTruthy();
  });

  it('calls onRemovePendingVoice when voice remove button clicked', () => {
    const onRemovePendingVoice = vi.fn();
    render(
      <ChatInputArea
        {...BASE_PROPS}
        pendingVoice="data:audio/webm;base64,abc"
        onRemovePendingVoice={onRemovePendingVoice}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /remove voice/i }));
    expect(onRemovePendingVoice).toHaveBeenCalled();
  });

  it('shows error messages', () => {
    render(<ChatInputArea {...BASE_PROPS} voiceUploadError="Upload failed" />);
    expect(screen.getByText('Upload failed')).toBeTruthy();
  });

  it('shows attachment error messages', () => {
    render(
      <ChatInputArea {...BASE_PROPS} attachmentUploadError="File too large" />,
    );
    expect(screen.getByText('File too large')).toBeTruthy();
  });

  it('shows voice recorder error', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        voiceRecorder={{
          isSupported: true,
          isRecording: false,
          recordingTimeSec: 0,
          error: 'Recording failed',
          liveText: '',
        }}
      />,
    );
    expect(screen.getByText('Recording failed')).toBeTruthy();
  });

  it('shows mic-denied error as translated message', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        voiceRecorder={{
          isSupported: true,
          isRecording: false,
          recordingTimeSec: 0,
          error: 'NotAllowedError: Permission denied',
          liveText: '',
        }}
      />,
    );
    expect(screen.queryByText('NotAllowedError: Permission denied')).toBeNull();
    expect(screen.getByRole('alert').textContent).toContain(
      'Microphone blocked. Allow it in your browser settings.',
    );
  });

  it('shows voice button when recorder is supported', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        voiceRecorder={{
          isSupported: true,
          isRecording: false,
          recordingTimeSec: 0,
          error: null,
          liveText: '',
        }}
      />,
    );
    expect(screen.getByRole('button', { name: /voice input/i })).toBeTruthy();
  });

  it('shows Stop recording when isRecording is true', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        voiceRecorder={{
          isSupported: true,
          isRecording: true,
          recordingTimeSec: 5,
          error: null,
          liveText: '',
        }}
      />,
    );
    expect(
      screen.getByRole('button', { name: /stop recording/i }),
    ).toBeTruthy();
  });

  it('shows recording time in mm:ss format', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        voiceRecorder={{
          isSupported: true,
          isRecording: true,
          recordingTimeSec: 75,
          error: null,
          liveText: '',
        }}
      />,
    );
    expect(screen.getByText(/1:15/)).toBeTruthy();
  });

  it('calls onVoiceToggle when voice button clicked', () => {
    const onVoiceToggle = vi.fn();
    render(
      <ChatInputArea
        {...BASE_PROPS}
        voiceRecorder={{
          isSupported: true,
          isRecording: false,
          recordingTimeSec: 0,
          error: null,
          liveText: '',
        }}
        onVoiceToggle={onVoiceToggle}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /voice input/i }));
    expect(onVoiceToggle).toHaveBeenCalled();
  });

  it('input is disabled when state is not AUTHENTICATED or AWAITING_RESPONSE', () => {
    render(
      <ChatInputArea {...BASE_PROPS} state={CHAT_STATES.UNAUTHENTICATED} />,
    );
    const input = screen.getByTestId('mention-input');
    expect(input.getAttribute('disabled')).not.toBeNull();
  });

  it('Send button requests persistent chat input focus recovery', () => {
    const onRequestInputFocus = vi.fn();
    render(
      <ChatInputArea
        {...BASE_PROPS}
        onRequestInputFocus={onRequestInputFocus}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /send/i }));

    expect(onRequestInputFocus).toHaveBeenCalledOnce();
  });

  it('Queue-message button requests persistent chat input focus recovery', () => {
    const onRequestInputFocus = vi.fn();

    render(
      <ChatInputArea
        {...BASE_PROPS}
        state={CHAT_STATES.AWAITING_RESPONSE}
        inputValue="hello"
        onRequestInputFocus={onRequestInputFocus}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /queue message/i }));

    expect(onRequestInputFocus).toHaveBeenCalledOnce();
  });

  it('Steer-message button calls onSteer and requests persistent focus recovery', () => {
    const onSteer = vi.fn();
    const onRequestInputFocus = vi.fn();

    render(
      <ChatInputArea
        {...BASE_PROPS}
        state={CHAT_STATES.AWAITING_RESPONSE}
        inputValue="adjust course"
        onSteer={onSteer}
        onRequestInputFocus={onRequestInputFocus}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /steer message/i }));

    expect(onSteer).toHaveBeenCalledOnce();
    expect(onRequestInputFocus).toHaveBeenCalledOnce();
  });

  it('labels steer fallback as next-turn guidance when live steer is unavailable', () => {
    render(
      <ChatInputArea
        {...BASE_PROPS}
        state={CHAT_STATES.AWAITING_RESPONSE}
        inputValue="adjust course"
        steerMode="next"
      />,
    );

    expect(
      screen.getByRole('button', { name: /queue guidance for next turn/i }),
    ).toBeTruthy();
    expect(screen.getByText('Next')).toBeTruthy();
  });
});
