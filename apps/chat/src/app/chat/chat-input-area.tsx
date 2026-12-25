import {
  AlertCircle,
  CornerDownRight,
  MicOff,
  Mic,
  Plus,
  ArrowUp,
  Square,
  X,
} from 'lucide-react';
import { useRef, useState } from 'react';
import { MentionInput } from './mention-input';
import { FileMentionDropdown } from './file-mention-dropdown';
import { CHAT_STATES } from './chat-state';
import type { PlaygroundEntryItem } from './use-playground-files';
import { FileIcon } from '../file-icon';
import { useT } from '../i18n';

const ACCEPT_FILES =
  'image/*,audio/*,.pdf,.doc,.docx,.xls,.xlsx,.csv,.txt,.json,.md,.rtf,application/pdf,text/plain,text/csv,application/json';

export interface ChatInputAreaProps {
  state: string;
  inputValue: string;
  modelMenu?: React.ReactNode;
  emptyThread?: boolean;
  onInputChange: (value: string, cursor: number) => void;
  onCursorChange: (cursor: number) => void;
  onKeyDown: (e: React.KeyboardEvent) => void;
  onPaste: (e: React.ClipboardEvent) => void;
  placeholder: string;
  chatInputRef: React.RefObject<HTMLDivElement | null>;
  mentionOpen: boolean;
  atMentionQuery: string;
  playgroundEntries: PlaygroundEntryItem[];
  onMentionSelect: (path: string) => void;
  onMentionClose: () => void;
  pendingImages: { url: string; filename: string }[];
  pendingAttachments: Array<{ filename: string; name: string }>;
  pendingVoice: string | null;
  voiceRecorder: {
    isSupported: boolean;
    isRecording: boolean;
    recordingTimeSec: number;
    liveText: string;
    error: string | null;
  };
  voiceUploadError: string | null;
  attachmentUploadError: string | null;
  onRemovePendingImage: (index: number) => void;
  onRemovePendingAttachment: (index: number) => void;
  onRemovePendingVoice: () => void;
  onFileChange: (e: React.ChangeEvent<HTMLInputElement>) => void;
  onSend: () => void;
  onSteer?: () => void;
  onRequestInputFocus: () => void;
  onInterrupt: () => void;
  onVoiceToggle: () => void;
  maxPendingTotal: number;
  workingElapsedMs?: number;
  steerMode?: 'live' | 'next';
}

export function ChatInputArea({
  state,
  inputValue,
  modelMenu,
  emptyThread,
  onInputChange,
  onCursorChange,
  onKeyDown,
  onPaste,
  placeholder,
  chatInputRef,
  mentionOpen,
  atMentionQuery,
  playgroundEntries,
  onMentionSelect,
  onMentionClose,
  pendingImages,
  pendingAttachments,
  pendingVoice,
  voiceRecorder,
  voiceUploadError,
  attachmentUploadError,
  onRemovePendingImage,
  onRemovePendingAttachment,
  onRemovePendingVoice,
  onFileChange,
  onSend,
  onSteer,
  onRequestInputFocus,
  onInterrupt,
  onVoiceToggle,
  maxPendingTotal,
  steerMode = 'live',
}: ChatInputAreaProps) {
  const t = useT();
  const fileInputRef = useRef<HTMLInputElement>(null);
  const [dismissedVoiceError, setDismissedVoiceError] = useState<string | null>(
    null,
  );

  const isWorking = state === CHAT_STATES.AWAITING_RESPONSE;
  const isReady = state === CHAT_STATES.AUTHENTICATED;
  const canType = isReady || isWorking;
  const steerIsLive = steerMode === 'live';
  const hasText = inputValue.trim().length > 0;
  const canAttach =
    isReady &&
    pendingImages.length + pendingAttachments.length < maxPendingTotal;

  const rawVoiceError = voiceRecorder.error;
  const isMicDenied =
    rawVoiceError !== null &&
    (rawVoiceError.toLowerCase().includes('permission') ||
      rawVoiceError.toLowerCase().includes('denied') ||
      rawVoiceError.toLowerCase().includes('notallowed'));
  const voiceErrorMsg =
    rawVoiceError === null
      ? null
      : rawVoiceError === dismissedVoiceError
        ? null
        : isMicDenied
          ? t('chat.input.micDenied')
          : rawVoiceError;

  const activeError =
    voiceErrorMsg ?? voiceUploadError ?? attachmentUploadError;

  return (
    <div
      className="shrink-0 px-3 pt-2 sm:px-4 md:px-6 bg-[var(--pwa-safe-area-bg)]"
      style={{
        paddingBottom: 'max(0.75rem, var(--sab))',
      }}
    >
      {emptyThread &&
        !activeError &&
        !pendingImages.length &&
        !pendingVoice &&
        !pendingAttachments.length && (
          <h2 className="chat-welcome text-center text-2xl font-semibold tracking-tight text-foreground sm:text-3xl">
            {t('chat.input.welcome')}
          </h2>
        )}
      <div
        className="relative mx-auto flex w-full max-w-[760px] flex-col gap-1 rounded-[22px] border border-border bg-card p-1.5 shadow-sm transition-colors focus-within:border-ring sm:p-2"
        data-working={isWorking ? 'true' : undefined}
      >
        {(pendingImages.length > 0 ||
          pendingVoice ||
          pendingAttachments.length > 0) && (
          <div className="flex min-w-0 items-center gap-2 overflow-x-auto overscroll-x-contain px-2 py-2">
            {pendingVoice && (
              <div className="relative flex shrink-0 items-center gap-2 px-3 py-1 rounded-xl border border-border bg-muted">
                <audio
                  src={pendingVoice}
                  controls
                  className="max-h-10 w-full min-w-[160px]"
                />
                <button
                  type="button"
                  onClick={onRemovePendingVoice}
                  className="absolute -top-1.5 -right-1.5 size-7 sm:size-6 rounded-full border border-border bg-card text-foreground flex items-center justify-center hover:bg-muted shadow-sm"
                  aria-label={t('chat.input.removeVoice')}
                >
                  <X className="size-3" aria-hidden />
                </button>
              </div>
            )}
            {pendingImages.map((img, i) => (
              <div key={`img-${i}`} className="relative inline-block shrink-0">
                <img
                  src={img.url}
                  alt={img.filename}
                  className="size-14 object-cover rounded-xl border border-border"
                />
                <button
                  type="button"
                  onClick={() => onRemovePendingImage(i)}
                  className="absolute -top-1.5 -right-1.5 size-7 sm:size-6 rounded-full border border-border bg-card text-foreground flex items-center justify-center hover:bg-muted shadow-sm"
                  aria-label={t('chat.input.removeImage')}
                  aria-description={img.filename}
                >
                  <X className="size-3" aria-hidden />
                </button>
              </div>
            ))}
            {pendingAttachments.map((a, i) => (
              <div
                key={`att-${i}`}
                className="relative flex shrink-0 items-center gap-2 pl-3 pr-1.5 py-1.5 min-h-12 rounded-xl border border-border bg-muted max-w-[min(85%,240px)]"
              >
                <FileIcon
                  pathOrName={a.name}
                  size={16}
                  className="shrink-0 text-muted-foreground"
                />
                <span
                  className="text-xs truncate text-foreground min-w-0"
                  title={a.name}
                >
                  {a.name}
                </span>
                <button
                  type="button"
                  onClick={() => onRemovePendingAttachment(i)}
                  className="shrink-0 size-8 sm:size-7 rounded-full text-muted-foreground flex items-center justify-center hover:bg-background hover:text-foreground"
                  aria-label={t('chat.input.removeAttachment')}
                  aria-description={a.name}
                >
                  <X className="size-3" aria-hidden />
                </button>
              </div>
            ))}
          </div>
        )}
        {activeError && (
          <div
            role="alert"
            className="flex max-h-[18dvh] overflow-y-auto items-start gap-2 rounded-xl border border-destructive/25 bg-destructive/5 px-3 py-2 text-sm text-foreground"
          >
            {isMicDenied ? (
              <MicOff className="size-4 shrink-0 mt-0.5" aria-hidden />
            ) : (
              <AlertCircle className="size-4 shrink-0 mt-0.5" aria-hidden />
            )}
            <span className="min-w-0 flex-1 [overflow-wrap:anywhere]">
              {activeError}
            </span>
            {voiceErrorMsg && (
              <button
                type="button"
                onClick={() => setDismissedVoiceError(rawVoiceError)}
                className="shrink-0 size-4 flex items-center justify-center text-red-400/60 hover:text-red-300 transition-colors"
                aria-label={t('common.close')}
              >
                <X className="size-3" />
              </button>
            )}
          </div>
        )}
        <div
          className="relative min-w-0 px-2.5"
          title={
            state === CHAT_STATES.AUTHENTICATED
              ? t('chat.input.typeAt')
              : undefined
          }
        >
          <MentionInput
            inputRef={chatInputRef}
            id="chat-input"
            value={inputValue}
            onChange={(v) => onInputChange(v, v.length)}
            onValueAndCursor={onInputChange}
            onCursorChange={onCursorChange}
            placeholder={placeholder}
            disabled={!canType}
            onKeyDown={onKeyDown}
            onPaste={onPaste}
            className={`w-full bg-transparent ${voiceRecorder.isRecording ? 'opacity-0' : ''}`}
          />
          {voiceRecorder.isRecording && (
            <div className="absolute inset-0 z-10 flex items-center px-3 overflow-hidden pointer-events-none">
              <span className="text-sm text-foreground/80 break-words line-clamp-1 italic">
                {voiceRecorder.liveText || t('chat.input.listening')}
              </span>
            </div>
          )}
        </div>
        <FileMentionDropdown
          open={mentionOpen}
          query={atMentionQuery}
          entries={playgroundEntries}
          anchorRef={chatInputRef}
          onSelect={onMentionSelect}
          onClose={onMentionClose}
        />
        <div className="flex min-w-0 flex-wrap items-center gap-1">
          <input
            ref={fileInputRef}
            type="file"
            accept={ACCEPT_FILES}
            multiple
            className="hidden"
            onChange={onFileChange}
          />
          {!isWorking && (
            <button
              type="button"
              onClick={() => fileInputRef.current?.click()}
              disabled={!canAttach}
              className="size-11 sm:size-9 rounded-full flex items-center justify-center text-foreground hover:bg-muted transition-colors shrink-0 disabled:opacity-50"
              title={t('chat.input.attachFiles')}
              aria-label={t('chat.input.attachFiles')}
            >
              <Plus className="size-5" aria-hidden />
            </button>
          )}
          {canType && modelMenu}
          <div className="ml-auto flex shrink-0 items-center gap-1">
            {voiceRecorder.isSupported && !isWorking && (
              <button
                type="button"
                onClick={onVoiceToggle}
                disabled={!isReady}
                className={`rounded-full flex items-center justify-center transition-colors shrink-0 ${
                  voiceRecorder.isRecording
                    ? 'min-w-11 sm:min-w-9 h-11 sm:h-9 px-1.5 bg-destructive/90 hover:bg-destructive text-white'
                    : 'size-11 sm:size-9 text-muted-foreground hover:bg-muted hover:text-foreground'
                }`}
                title={
                  voiceRecorder.isRecording
                    ? t('chat.input.stopRecording')
                    : t('chat.input.voiceInput')
                }
                aria-label={
                  voiceRecorder.isRecording
                    ? t('chat.input.stopRecording')
                    : t('chat.input.voiceInput')
                }
              >
                {voiceRecorder.isRecording ? (
                  <>
                    <span className="w-2 h-2 rounded-full bg-white animate-pulse shrink-0" />
                    <span className="text-xs tabular-nums ml-1 truncate">
                      {Math.floor(voiceRecorder.recordingTimeSec / 60)}:
                      {(voiceRecorder.recordingTimeSec % 60)
                        .toString()
                        .padStart(2, '0')}
                    </span>
                  </>
                ) : (
                  <Mic className="size-3.5 sm:size-4" />
                )}
              </button>
            )}
            {isWorking ? (
              <div className="flex shrink-0 items-center gap-1">
                {hasText && (
                  <>
                    <button
                      type="button"
                      onMouseDown={(e) => e.preventDefault()}
                      onClick={() => {
                        onSend();
                        onRequestInputFocus();
                      }}
                      className="h-11 sm:h-9 rounded-full flex items-center justify-center gap-1.5 bg-primary px-2.5 text-primary-foreground hover:opacity-90"
                      aria-label={t('chat.input.queueMessage')}
                      title={t('chat.input.queueMessageTitle')}
                    >
                      <ArrowUp className="size-5" aria-hidden />
                      <span className="hidden sm:inline text-xs font-medium">
                        {t('chat.input.queueShort')}
                      </span>
                    </button>
                    <button
                      type="button"
                      onMouseDown={(e) => e.preventDefault()}
                      onClick={() => {
                        onSteer?.();
                        onRequestInputFocus();
                      }}
                      className="h-11 sm:h-9 rounded-full flex items-center justify-center gap-1.5 bg-muted px-2.5 text-foreground transition-colors hover:bg-muted/70"
                      aria-label={t(
                        steerIsLive
                          ? 'chat.input.steerMessage'
                          : 'chat.input.steerNextMessage',
                      )}
                      title={t(
                        steerIsLive
                          ? 'chat.input.steerMessageTitle'
                          : 'chat.input.steerNextMessageTitle',
                      )}
                    >
                      <CornerDownRight className="size-3.5 sm:size-4" />
                      <span className="hidden sm:inline text-xs font-medium">
                        {t(
                          steerIsLive
                            ? 'chat.input.steerShort'
                            : 'chat.input.steerNextShort',
                        )}
                      </span>
                    </button>
                  </>
                )}
                <button
                  type="button"
                  onClick={onInterrupt}
                  className="size-11 sm:size-9 rounded-full flex items-center justify-center bg-foreground text-background transition-colors hover:opacity-85"
                  title={t('chat.input.stop')}
                  aria-label={t('chat.input.stop')}
                >
                  <Square className="size-3 sm:size-3.5 fill-current" />
                </button>
              </div>
            ) : (
              <button
                type="button"
                onMouseDown={(e) => e.preventDefault()}
                onClick={() => {
                  onSend();
                  onRequestInputFocus();
                }}
                disabled={!isReady}
                className="size-11 sm:size-9 rounded-full flex items-center justify-center bg-primary text-primary-foreground disabled:opacity-50 transition-colors hover:opacity-90"
                aria-label={t('chat.input.send')}
              >
                <ArrowUp className="size-5" aria-hidden />
              </button>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
