import { ModelPreview } from './model-preview';
import type { AttachmentMetadata } from '@shared/types';
import { useVirtualizer } from '@tanstack/react-virtual';
import {
  forwardRef,
  memo,
  useCallback,
  useEffect,
  useImperativeHandle,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import {
  Brain,
  Check,
  Clock,
  Copy,
  CornerDownRight,
  RefreshCcw,
  RotateCw,
  User,
  Play,
  Square,
  Binoculars,
  Eye,
  Hammer,
  MessagesSquare,
  Sprout,
  WandSparkles,
  Zap,
  type LucideIcon,
} from 'lucide-react';
import { buildApiUrl, getAuthTokenForRequest } from '../api-url';
import { useLocalTts } from './use-local-tts';
import { API_PATH_UPLOADS_BY_FILENAME } from '@shared/api-paths';
import { FileIcon } from '../file-icon';
import { formatCompactInteger } from '../agent-thinking-utils';
import { parseMessageBodyParts, pathDisplayName } from './mention-utils';
import { ThinkingState } from './thinking-state';
import {
  AVATAR_USER,
  BUBBLE_USER,
  PROSE_MESSAGE,
} from '../ui-classes';
import { useAvatarConfig } from '../avatar-config-context';

import {
  normalizeBarePreElementsInContainer,
  stringHash32,
  wrapBarePreElementsInHtmlString,
} from './markdown-bare-pre';
import { renderMarkdown } from './markdown-cache';
import {
  AGENT_WORK_MODE_TITLES,
  parseAgentModeText,
  type AgentWorkMode,
} from './agent-mode-markers';
import { assistantReplyText, formatAssistantReply } from './display-answer';
import { prepareUserMessageMarkdownForRender } from './user-markdown-prep';
import {
  estimateMessageHeight,
  estimateStreamingHeight,
  computeTightBubbleWidth,
  onPretextFontsReady,
} from './pretext-height';
import { useI18n } from '../i18n';
import { copyTextToClipboard } from '../browser-compat';

let prismLoaderPromise: Promise<
  typeof import('../file-explorer/prism-loader')
> | null = null;

function getPrismLoader() {
  if (!prismLoaderPromise) {
    prismLoaderPromise = import('../file-explorer/prism-loader');
  }
  return prismLoaderPromise;
}

const PRISM_LANG_LABEL: Record<string, string> = {
  none: 'Plain text',
  typescript: 'TypeScript',
  ts: 'TypeScript',
  javascript: 'JavaScript',
  js: 'JavaScript',
  tsx: 'TSX',
  jsx: 'JSX',
  json: 'JSON',
  yaml: 'YAML',
  yml: 'YAML',
  python: 'Python',
  py: 'Python',
  bash: 'Bash',
  sh: 'Shell',
  rust: 'Rust',
  go: 'Go',
  css: 'CSS',
  html: 'HTML',
  sql: 'SQL',
};

function annotateChatCodeBlockLabels(root: HTMLElement): void {
  root.querySelectorAll('pre > code[class*="language-"]').forEach((el) => {
    const code = el as HTMLElement;
    const pre = code.parentElement;
    if (!pre || pre.tagName !== 'PRE') return;
    const m = /(?:^|\s)language-([\w-]+)/.exec(code.className);
    const id = m?.[1]?.toLowerCase() ?? '';
    if (!id) return;
    pre.setAttribute(
      'data-code-lang',
      PRISM_LANG_LABEL[id] ??
        id.charAt(0).toUpperCase() + id.slice(1).replace(/[-_]/g, ' '),
    );
  });
}

function schedulePrismHighlightForRoot(
  root: HTMLElement,
  shouldAbort: () => boolean,
): void {
  getPrismLoader().then((m) => {
    if (shouldAbort() || !root.isConnected) return;
    for (const el of root.querySelectorAll('pre code')) {
      if (shouldAbort() || !root.isConnected) return;
      try {
        m.highlightCodeElement(el as HTMLElement);
      } catch {
        // Plain text remains usable if highlighting fails.
      }
    }
  });
}

const USER_MESSAGE_MARKDOWN_CLASS =
  'chat-user-markdown-body max-w-none min-w-0 text-sm sm:text-[14px] leading-relaxed break-words text-user-bubble-foreground [&_p]:inline [&_p]:my-0 [&_ul]:my-1 [&_ol]:my-1 [&_pre]:block [&_pre]:w-full [&_pre]:min-w-0 [&_pre]:shrink-0 [&_pre]:basis-full [&_pre]:bg-background [&_pre]:text-foreground [&_pre]:border-border [&_pre_code]:text-foreground [&_pre]:mt-2';

const COPY_SUCCESS_FEEDBACK_MS = 2000;

const COPY_BUTTON_CLASS_USER =
  'inline-flex shrink-0 items-center justify-center rounded-md p-1 text-user-bubble-foreground/75 hover:text-user-bubble-foreground hover:bg-black/10 focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-user-bubble-foreground/50';
const COPY_BUTTON_CLASS_ASSISTANT =
  'inline-flex shrink-0 items-center justify-center rounded-md p-1 text-muted-foreground hover:text-foreground hover:bg-muted/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-ring';

function messageAnchorId(msg: ChatMessage, index: number): string {
  return `chat-message-${stringHash32(msg.id ?? `${msg.created_at}-${msg.role}-${index}`)}`;
}

function messageTimeMs(msg: ChatMessage): number | null {
  const time = Date.parse(msg.created_at);
  return Number.isFinite(time) ? time : null;
}

function CopyRawMessageButton({
  rawText,
  visualVariant,
}: {
  rawText: string;
  visualVariant: 'user' | 'assistant';
}) {
  const { t } = useI18n();
  const [copied, setCopied] = useState(false);
  const timeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const clearTimer = useCallback(() => {
    if (timeoutRef.current !== null) {
      clearTimeout(timeoutRef.current);
      timeoutRef.current = null;
    }
  }, []);

  useEffect(() => () => clearTimer(), [clearTimer]);

  const handleClick = useCallback(async () => {
    if (!rawText) return;
    if (await copyTextToClipboard(rawText)) {
      setCopied(true);
      clearTimer();
      timeoutRef.current = setTimeout(
        () => setCopied(false),
        COPY_SUCCESS_FEEDBACK_MS,
      );
    } else {
      setCopied(false);
    }
  }, [rawText, clearTimer]);

  if (!rawText) return null;

  const btnClass =
    visualVariant === 'user'
      ? COPY_BUTTON_CLASS_USER
      : COPY_BUTTON_CLASS_ASSISTANT;

  const idleLabel =
    visualVariant === 'user'
      ? t('message.copyRawUser')
      : t('message.copyRawAssistant');
  const copiedLabel = t('common.copied');

  return (
    <button
      type="button"
      onClick={() => void handleClick()}
      className={btnClass}
      title={copied ? copiedLabel : idleLabel}
      aria-label={copied ? copiedLabel : idleLabel}
    >
      {copied ? (
        <Check className="size-3.5" aria-hidden />
      ) : (
        <Copy className="size-3.5" aria-hidden />
      )}
    </button>
  );
}

const MarkdownWithPrism = memo(
  function MarkdownWithPrism({
    html,
    className,
    codeLangBadge,
  }: {
    html: string;
    className?: string;
    codeLangBadge?: boolean;
  }) {
    const ref = useRef<HTMLDivElement>(null);
    const htmlForDom = useMemo(
      () => wrapBarePreElementsInHtmlString(html),
      [html],
    );
    useLayoutEffect(() => {
      if (!ref.current) return;
      const root = ref.current;
      let cancelled = false;
      const shouldAbort = () => cancelled;
      normalizeBarePreElementsInContainer(root);
      if (codeLangBadge) annotateChatCodeBlockLabels(root);
      schedulePrismHighlightForRoot(root, shouldAbort);
      return () => {
        cancelled = true;
      };
    }, [htmlForDom, codeLangBadge]);
    return (
      <div
        ref={ref}
        className={className}
        dangerouslySetInnerHTML={{ __html: htmlForDom }}
      />
    );
  },
  (prev, next) =>
    prev.html === next.html &&
    prev.className === next.className &&
    prev.codeLangBadge === next.codeLangBadge,
);

const AGENT_WORK_MODE_ICONS: Record<AgentWorkMode, LucideIcon> = {
  dialog: MessagesSquare,
  sideEffects: Zap,
  greenfield: Sprout,
  brownfield: Hammer,
  overseer: Eye,
  exploring: Binoculars,
  casting: WandSparkles,
  building: Hammer,
};

/** An assistant reply with the work modes it announced shown as small muted icons before its first line. */
function AssistantMarkdown({
  body,
  cacheKey,
  streaming = false,
}: {
  body: string;
  cacheKey?: string;
  streaming?: boolean;
}) {
  const { t } = useI18n();
  const { modes, text } = useMemo(
    () => parseAgentModeText(body, streaming),
    [body, streaming],
  );
  const markdown = (
    <MarkdownWithPrism
      html={renderMarkdown(text, cacheKey)}
      className={PROSE_MESSAGE}
    />
  );
  if (!modes.length) return markdown;
  const names = modes.map((mode) => AGENT_WORK_MODE_TITLES[mode]);
  const label = t('message.mode', { modes: names.join(' → ') });
  return (
    <div className="flow-root">
      <span
        className="float-left mr-1.5 mt-[0.3rem] inline-flex items-center gap-0.5 text-muted-foreground/60"
        title={label}
        aria-label={label}
        role="img"
        data-testid="agent-work-modes"
      >
        {modes.map((mode, index) => {
          const Icon = AGENT_WORK_MODE_ICONS[mode];
          return <Icon key={`${mode}-${index}`} className="size-3" aria-hidden />;
        })}
      </span>
      {markdown}
    </div>
  );
}

function userMessageMarkdownPartKey(index: number, content: string): string {
  return `umd-${index}-${content.length}-${stringHash32(content)}`;
}

function MentionChipIcon({ path }: { path: string }) {
  return (
    <FileIcon pathOrName={path} size={12} className="shrink-0 opacity-90" />
  );
}

function MessageBodyWithMentions({
  body,
  messageId,
}: {
  body: string;
  messageId?: string;
}) {
  const parts = parseMessageBodyParts(body);
  return (
    <div className="flex w-full min-w-0 flex-wrap items-start gap-x-1.5 gap-y-1">
      {parts.map((part, i) => {
        if (part.type === 'mention') {
          return (
            <span
              key={`${i}-${part.path}`}
              className="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 text-xs font-medium bg-black/10 border border-black/15 text-user-bubble-foreground shadow-sm"
              title={part.path}
            >
              <MentionChipIcon path={part.path} />
              <span className="truncate max-w-[120px] sm:max-w-[160px]">
                {pathDisplayName(part.path)}
              </span>
            </span>
          );
        }
        if (!part.content) return null;
        return (
          <MarkdownWithPrism
            key={userMessageMarkdownPartKey(i, part.content)}
            html={renderMarkdown(
              prepareUserMessageMarkdownForRender(part.content),
              messageId ? `user-${messageId}-${i}` : undefined,
            )}
            className={USER_MESSAGE_MARKDOWN_CLASS}
            codeLangBadge
          />
        );
      })}
    </div>
  );
}

export interface ChatMessage {
  id?: string;
  role: string;
  body: string;
  structuredOutput?: unknown;
  created_at: string;
  imageUrls?: string[];
  attachmentFilenames?: string[];
  attachments?: AttachmentMetadata[];
  story?: Array<{
    id: string;
    type: string;
    message: string;
    timestamp: string;
    details?: string;
    command?: string;
    path?: string;
  }>;
  activityId?: string;
  optimistic?: boolean;
  queued?: boolean;
  queueStatus?: 'queued' | 'next' | 'steering';
  usage?: { inputTokens: number; outputTokens: number };
  model?: string;
}

/** Sentinel inserted into the message list when a conversation reset happens. */
export interface ConversationResetSeparator {
  kind: 'reset_separator';
  resetAt: string;
}

export type ChatListItem = ChatMessage | ConversationResetSeparator;

function isResetSeparator(
  item: ChatListItem,
): item is ConversationResetSeparator {
  return (item as ConversationResetSeparator).kind === 'reset_separator';
}

function ResetSeparatorRow({ resetAt }: { resetAt: string }) {
  const { locale, t } = useI18n();
  const d = new Date(resetAt);
  const label = d.toLocaleString(locale, {
    month: 'short',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
  });
  return (
    <div
      className="flex items-center gap-3 py-2 select-none"
      role="separator"
      aria-label={t('message.resetOn', { time: label })}
    >
      <div className="flex-1 h-px bg-border/40" />
      <span className="inline-flex items-center gap-1.5 text-[11px] font-medium text-muted-foreground/60 whitespace-nowrap">
        <RefreshCcw className="size-3 shrink-0" aria-hidden />
        {t('message.resetBefore', { time: label })}
      </span>
      <div className="flex-1 h-px bg-border/40" />
    </div>
  );
}

function formatTime(iso: string, locale: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  return new Intl.DateTimeFormat(locale, {
    hour: 'numeric',
    minute: '2-digit',
  }).format(d);
}

function getUploadSrc(filename: string, conversationId = 'default'): string {
  const base = API_PATH_UPLOADS_BY_FILENAME(filename);
  const path = buildApiUrl(
    `${base}?conversationId=${encodeURIComponent(conversationId)}`,
  );
  const token = getAuthTokenForRequest();
  return token ? `${path}&token=${encodeURIComponent(token)}` : path;
}

const ROW_GAP = 28;
const DEFAULT_MAX_WIDTH = 'max-w-[90%] sm:max-w-[85%] md:max-w-[80%]';
const FULL_WIDTH = 'max-w-full';
/**
 * Fraction of the scroll-container width used as the bubble width for
 * estimating text-wrap line count via Pretext.js.
 */
const USER_BUBBLE_WIDTH_FRACTION = 0.8;
/**
 * Minimum character growth before the streaming bubble height is recalculated.
 * Avoids a full layout() pass on every 16 ms animation frame during streaming.
 */
const STREAMING_HEIGHT_THROTTLE_CHARS = 80;

function isNoOutputMessage(msg: ChatMessage, noOutputBody?: string): boolean {
  return (
    msg.role === 'assistant' && !!noOutputBody && msg.body === noOutputBody
  );
}

const MessageRow = memo(
  function MessageRow({
    msg,
    maxWidthClass = DEFAULT_MAX_WIDTH,
    onRetry,
    isNoOutput,
    containerWidthPx,
    fontsVersion,
    onPlay,
    playingId,
    conversationId,
    anchorId,
    isFocused,
  }: {
    msg: ChatMessage;
    maxWidthClass?: string;
    onRetry?: () => void;
    isNoOutput?: boolean;
    /** Scroll-container pixel width: used to compute tight bubble widths. */
    containerWidthPx?: number;
    /** Increments after web fonts finish loading so bubble width re-measures. */
    fontsVersion?: number;
    onPlay?: (id: string, text: string) => void;
    playingId?: string | null;
    conversationId?: string;
    anchorId: string;
    isFocused?: boolean;
  }) {
    const { locale, t } = useI18n();
    const { userAvatarUrl } = useAvatarConfig();
    const isUser = msg.role === 'user';
    const { text: replyText, isJson: isJsonReply } = useMemo(
      () => isUser ? { text: msg.body, isJson: false } : formatAssistantReply(msg.body, msg.structuredOutput),
      [isUser, msg.body, msg.structuredOutput],
    );

    // Compute tight bubble width for plain short user messages.
    // Skip when: role is assistant, message has images, message has code blocks,
    // or we have no container measurement yet.
    void fontsVersion;
    const tightMaxWidth =
      isUser &&
      !msg.imageUrls?.length &&
      !msg.attachmentFilenames?.length &&
      !msg.body.includes('```') &&
      containerWidthPx
        ? computeTightBubbleWidth(
            msg.body,
            containerWidthPx * USER_BUBBLE_WIDTH_FRACTION,
          )
        : undefined;

    return (
      <div
        id={anchorId}
        data-message-id={msg.id}
        data-message-created-at={msg.created_at}
        data-conversation-id={conversationId}
        className={`scroll-mt-24 flex rounded-2xl transition-[background-color,box-shadow] duration-300 ${isUser ? 'flex-row-reverse sm:gap-3 md:gap-4' : ''} ${isFocused ? 'bg-muted ring-2 ring-ring' : ''}`}
      >
        {isUser && (
          <div className="hidden shrink-0 sm:block">
            {userAvatarUrl ? (
              <div className={`${AVATAR_USER} overflow-hidden`}>
                <img
                  src={userAvatarUrl}
                  alt=""
                  className="size-full object-cover"
                />
              </div>
            ) : (
              <div className={AVATAR_USER}>
                <User className="size-3.5 sm:size-4" />
              </div>
            )}
          </div>
        )}
        <div
          className={`flex-1 min-w-0 ${isUser ? 'flex justify-end' : ''}`}
        >
          <div
            className={`min-w-0 ${isUser ? `${maxWidthClass} ${BUBBLE_USER}` : ''}`}
            style={
              tightMaxWidth !== undefined
                ? { maxWidth: tightMaxWidth }
                : undefined
            }
          >
            {isUser ? (
              <>
                {msg.imageUrls?.length ? (
                  <div className="flex flex-col gap-2">
                    <div className="flex flex-wrap gap-2">
                      {msg.imageUrls.map((filename) => (
                        <img
                          key={filename}
                          src={getUploadSrc(filename, conversationId)}
                          alt={msg.attachments?.find(a => a.storedFilename === filename)?.originalFilename ?? filename}
                          title={msg.attachments?.find(a => a.storedFilename === filename)?.originalFilename ?? filename}
                          loading="lazy"
                          className="max-w-full max-h-48 rounded-lg object-contain bg-black/10"
                        />
                      ))}
                    </div>
                    {msg.body ? (
                      <MessageBodyWithMentions body={msg.body} />
                    ) : null}
                  </div>
                ) : (
                  <MessageBodyWithMentions body={msg.body} messageId={msg.id} />
                )}
                {!!msg.attachmentFilenames?.length && (
                  <div className="flex flex-wrap gap-2 mt-2">
                    {msg.attachmentFilenames.map(filename => {
                      const name = msg.attachments?.find(a => a.storedFilename === filename)?.originalFilename ?? filename;
                      return <a key={filename} href={getUploadSrc(filename, conversationId)} download={name} className="inline-flex items-center gap-1 rounded border px-2 py-1 text-sm">
                        <FileIcon pathOrName={name} className="size-4" />{name}
                      </a>;
                    })}
                  </div>
                )}
                <div className="text-xs mt-1.5 sm:mt-2 text-user-bubble-foreground/75 flex items-center justify-between gap-2 min-h-[1.25rem]">
                  <p className="flex flex-wrap items-center gap-1.5 min-w-0">
                    {formatTime(msg.created_at, locale)}
                    {(msg.queued || msg.queueStatus) && (
                      <span className="inline-flex items-center gap-0.5 px-1.5 py-0.5 rounded-full bg-black/10 border border-black/15 text-user-bubble-foreground text-[10px] font-medium leading-none">
                        {msg.queueStatus === 'next' ||
                        msg.queueStatus === 'steering' ? (
                          <CornerDownRight className="size-2.5" aria-hidden />
                        ) : (
                          <Clock className="size-2.5" aria-hidden />
                        )}
                        {msg.queueStatus === 'next'
                          ? t('message.nextTurn')
                          : msg.queueStatus === 'steering'
                            ? t('message.steering')
                            : t('message.queued')}
                      </span>
                    )}
                  </p>
                  <CopyRawMessageButton
                    rawText={msg.body}
                    visualVariant="user"
                  />
                </div>
              </>
            ) : (
              <>
                {isJsonReply ? (
                  <pre className="overflow-x-auto whitespace-pre rounded-md bg-muted p-3 text-sm">
                    <code>{replyText}</code>
                  </pre>
                ) : (
                  <AssistantMarkdown
                    body={replyText}
                    cacheKey={msg.id ? `assistant-${msg.id}` : undefined}
                  />
                )}
                {msg.attachments?.map(file => {
                  const src = getUploadSrc(file.storedFilename, conversationId);
                  return <figure key={file.storedFilename} className="my-3 max-w-xl">
                    {file.mediaType === 'model/gltf-binary' ?
                      <ModelPreview file={file} conversationId={conversationId} /> :
                      file.kind === 'image' ?
                        <img src={src} loading="lazy" alt={file.caption || file.originalFilename} className="max-h-96 max-w-full rounded-xl object-contain" /> : null}
                    <figcaption className="mt-1 flex flex-wrap items-center gap-2 text-sm">
                      <a className="inline-flex items-center gap-1 break-all underline" href={src} download={file.originalFilename}>
                        <FileIcon pathOrName={file.originalFilename} className="size-4" />{file.originalFilename}
                      </a>
                      {file.caption && <span>{file.caption}</span>}
                    </figcaption>
                  </figure>;
                })}
                {isNoOutput && onRetry && (
                  <button
                    type="button"
                    onClick={onRetry}
                    className="mt-2 flex items-center gap-1.5 px-2.5 py-1.5 rounded-md text-sm font-medium bg-background/80 hover:bg-background border border-border text-foreground"
                  >
                    <RotateCw className="size-3.5" aria-hidden />
                    {t('common.retry')}
                  </button>
                )}
                <div className="mt-1.5 sm:mt-2 flex flex-wrap items-center justify-between gap-x-2 gap-y-0.5 min-h-[1.25rem]">
                  <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5 min-w-0">
                    <p className="text-xs text-muted-foreground flex flex-wrap items-center gap-x-2 gap-y-0.5">
                      {formatTime(msg.created_at, locale)}
                      {msg.usage && (
                        <span className="tabular-nums">
                          {formatCompactInteger(msg.usage.inputTokens)}{' '}
                          {t('header.inputShort')} /{' '}
                          {formatCompactInteger(msg.usage.outputTokens)}{' '}
                          {t('header.outputShort')}
                        </span>
                      )}
                    </p>
                    <CopyRawMessageButton
                      rawText={replyText}
                      visualVariant="assistant"
                    />
                    {!isJsonReply && msg.id && onPlay && (
                      <button
                        type="button"
                        onClick={() =>
                          msg.id &&
                          onPlay(msg.id, parseAgentModeText(replyText).text)
                        }
                        className={COPY_BUTTON_CLASS_ASSISTANT}
                        title={
                          playingId === msg.id
                            ? t('message.stopVoice')
                            : t('message.readAloud')
                        }
                        aria-label={
                          playingId === msg.id
                            ? t('message.stopVoice')
                            : t('message.readAloud')
                        }
                      >
                        {playingId === msg.id ? (
                          <Square className="size-3.5" aria-hidden />
                        ) : (
                          <Play className="size-3.5" aria-hidden />
                        )}
                      </button>
                    )}
                  </div>
                  <p
                    className="text-xs text-muted-foreground flex items-center gap-1 shrink-0 leading-none opacity-70"
                    title={
                      msg.model
                        ? t('message.processedBy', { model: msg.model })
                        : undefined
                    }
                  >
                    <Brain className="size-3 shrink-0" aria-hidden />
                    {msg.model ?? t('message.modelUnknown')}
                  </p>
                </div>
              </>
            )}
          </div>
        </div>
      </div>
    );
  },
  // Custom memo comparator: include containerWidthPx in the shallow check
  // only when it affects tight-width calculations (simple user messages).
  (prev, next) => {
    if (
      prev.msg !== next.msg ||
      prev.conversationId !== next.conversationId ||
      prev.maxWidthClass !== next.maxWidthClass ||
      prev.onRetry !== next.onRetry ||
      prev.isNoOutput !== next.isNoOutput ||
      prev.onPlay !== next.onPlay ||
      prev.playingId !== next.playingId ||
      prev.anchorId !== next.anchorId ||
      prev.isFocused !== next.isFocused
    ) {
      return false;
    }
    const needsTightWidth =
      prev.msg.role === 'user' &&
      !prev.msg.imageUrls?.length &&
      !prev.msg.body.includes('```');
    return needsTightWidth
      ? prev.containerWidthPx === next.containerWidthPx &&
        prev.fontsVersion === next.fontsVersion
      : true;
  },
);

export interface MessageListHandle {
  scrollToBottom: (behavior?: ScrollBehavior) => void;
  scrollToMessage: (request: MessageFocusRequest) => boolean;
  scrollToTimestamp: (timestamp: string) => boolean;
}

export interface MessageFocusRequest {
  messageId?: string;
  timestamp?: string;
}

export interface MessageListProps {
  messages: ChatListItem[];
  streamingText: string;
  isStreaming: boolean;
  lastUserMessage?: string | null;
  scrollRef?: React.RefObject<HTMLDivElement | null>;
  bothSidebarsCollapsed?: boolean;
  noOutputBody?: string;
  onRetry?: () => void;
  conversationId?: string;
}

export const MessageList = forwardRef<
  MessageListHandle | null,
  MessageListProps
>(function MessageList(
  {
    messages,
    streamingText,
    isStreaming,
    lastUserMessage,
    scrollRef,
    bothSidebarsCollapsed,
    noOutputBody,
    onRetry,
    conversationId,
  },
  ref,
) {
  const maxWidthClass = bothSidebarsCollapsed ? FULL_WIDTH : DEFAULT_MAX_WIDTH;

  // TanStack Virtual rerenders on resize, keeping this value current.
  const containerWidthPx = scrollRef?.current?.clientWidth ?? 640;

  const localTts = useLocalTts();
  const [fontsVersion, setFontsVersion] = useState(0);
  const [playingId, setPlayingId] = useState<string | null>(null);
  const [focusedAnchorId, setFocusedAnchorId] = useState<string | null>(null);
  const focusClearTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  // Keep a ref so the stable wrapper below never captures a stale closure.
  const playingIdRef = useRef(playingId);
  playingIdRef.current = playingId;
  const localTtsRef = useRef(localTts);
  localTtsRef.current = localTts;

  // Stable identity: never changes, so MessageRow memo is not invalidated
  // when playingId changes on an unrelated row.
  const handlePlay = useCallback((id: string, text: string) => {
    const tts = localTtsRef.current;
    if (playingIdRef.current === id) {
      tts.stop();
      setPlayingId(null);
    } else {
      tts.stop();
      setPlayingId(id);
      tts.speak(text).finally(() => {
        setPlayingId((curr) => (curr === id ? null : curr));
      });
    }
  }, []);

  const virtualizer = useVirtualizer({
    count: messages.length,
    getScrollElement: () => scrollRef?.current ?? null,
    estimateSize: (index) => {
      const item = messages[index];
      if (isResetSeparator(item)) return 48;
      const isUserItem = item.role === 'user';
      const messageWidth = isUserItem
        ? containerWidthPx * USER_BUBBLE_WIDTH_FRACTION
        : containerWidthPx;
      const text = isUserItem ? item.body : assistantReplyText(item.body, item.structuredOutput);
      return estimateMessageHeight(text, messageWidth, {
        hasCode: text.includes('```'),
      });
    },
    gap: ROW_GAP,
    overscan: 5,
  });

  const virtualItems = scrollRef ? virtualizer.getVirtualItems() : null;
  const totalHeight = scrollRef ? virtualizer.getTotalSize() : 0;
  const lastIndex = messages.length - 1;

  useEffect(() => {
    return onPretextFontsReady(() => {
      streamingHeightLenRef.current = null;
      streamingHeightCacheRef.current = undefined;
      setFontsVersion((v) => v + 1);
      virtualizer.measure();
    });
  }, [virtualizer]);

  const scrollToBottom = useCallback(
    (behavior: ScrollBehavior = 'smooth') => {
      if (lastIndex < 0) return;
      virtualizer.scrollToIndex(lastIndex, {
        align: 'end',
        behavior: behavior === 'smooth' ? 'smooth' : 'auto',
      });
    },
    [lastIndex, virtualizer],
  );

  const focusMessageAtIndex = useCallback(
    (index: number): boolean => {
      const item = messages[index];
      if (!item || isResetSeparator(item)) return false;
      const anchorId = messageAnchorId(item, index);
      setFocusedAnchorId(anchorId);
      if (focusClearTimerRef.current) clearTimeout(focusClearTimerRef.current);
      focusClearTimerRef.current = setTimeout(
        () =>
          setFocusedAnchorId((current) =>
            current === anchorId ? null : current,
          ),
        3200,
      );

      if (scrollRef?.current) {
        virtualizer.scrollToIndex(index, {
          align: 'center',
          behavior: 'smooth',
        });
      } else {
        requestAnimationFrame(() => {
          document
            .getElementById(anchorId)
            ?.scrollIntoView({ block: 'center', behavior: 'smooth' });
        });
      }
      return true;
    },
    [messages, scrollRef, virtualizer],
  );

  const scrollToMessage = useCallback(
    (request: MessageFocusRequest): boolean => {
      const messageId = request.messageId?.trim();
      if (messageId) {
        const exactIndex = messages.findIndex(
          (item) => !isResetSeparator(item) && item.id === messageId,
        );
        if (exactIndex >= 0) return focusMessageAtIndex(exactIndex);
      }

      const timestamp = request.timestamp?.trim() ?? '';
      const targetTime = Date.parse(timestamp);
      if (!Number.isFinite(targetTime) || messages.length === 0) return false;

      let beforeIndex = -1;
      let beforeTime = Number.NEGATIVE_INFINITY;
      let nearestIndex = -1;
      let nearestDistance = Number.POSITIVE_INFINITY;

      messages.forEach((item, index) => {
        if (isResetSeparator(item)) return;
        const time = messageTimeMs(item);
        if (time === null) return;
        if (time <= targetTime && time >= beforeTime) {
          beforeIndex = index;
          beforeTime = time;
        }
        const distance = Math.abs(time - targetTime);
        if (distance < nearestDistance) {
          nearestIndex = index;
          nearestDistance = distance;
        }
      });

      const index = beforeIndex >= 0 ? beforeIndex : nearestIndex;
      if (index < 0) return false;

      return focusMessageAtIndex(index);
    },
    [focusMessageAtIndex, messages],
  );

  const scrollToTimestamp = useCallback(
    (timestamp: string): boolean => {
      return scrollToMessage({ timestamp });
    },
    [scrollToMessage],
  );

  useImperativeHandle(
    ref,
    () => ({ scrollToBottom, scrollToMessage, scrollToTimestamp }),
    [scrollToBottom, scrollToMessage, scrollToTimestamp],
  );

  useEffect(() => {
    return () => {
      if (focusClearTimerRef.current) clearTimeout(focusClearTimerRef.current);
    };
  }, []);

  const hasScrolledToBottomOnMountRef = useRef(false);
  useEffect(() => {
    if (
      !scrollRef ||
      messages.length === 0 ||
      hasScrolledToBottomOnMountRef.current
    )
      return;
    hasScrolledToBottomOnMountRef.current = true;
    let cancelled = false;
    const id = requestAnimationFrame(() => {
      requestAnimationFrame(() => {
        if (cancelled || !scrollRef.current) return;
        virtualizer.scrollToIndex(messages.length - 1, {
          align: 'end',
          behavior: 'auto',
        });
      });
    });
    return () => {
      cancelled = true;
      cancelAnimationFrame(id);
    };
  }, [scrollRef, messages.length, virtualizer]);

  const listContent =
    scrollRef && virtualItems ? (
      <div
        className="w-full relative"
        style={
          { height: totalHeight, contain: 'layout' } as React.CSSProperties
        }
      >
        {virtualItems.map((virtualRow) => {
          const item = messages[virtualRow.index];
          if (isResetSeparator(item)) {
            const rowKey = `reset-${item.resetAt}-${virtualRow.index}`;
            return (
              <div
                key={rowKey}
                data-index={virtualRow.index}
                ref={virtualizer.measureElement}
                className="absolute left-0 w-full"
                style={{ top: virtualRow.start, minHeight: virtualRow.size }}
              >
                <ResetSeparatorRow resetAt={item.resetAt} />
              </div>
            );
          }
          const rowKey =
            item.id ??
            `msg-${virtualRow.index}-${item.created_at}-${item.role}`;
          const anchorId = messageAnchorId(item, virtualRow.index);
          return (
            <div
              key={rowKey}
              data-index={virtualRow.index}
              ref={virtualizer.measureElement}
              className="absolute left-0 w-full"
              style={{ top: virtualRow.start }}
            >
              <MessageRow
                msg={item}
                maxWidthClass={maxWidthClass}
                isNoOutput={isNoOutputMessage(item, noOutputBody)}
                onRetry={onRetry}
                containerWidthPx={containerWidthPx}
                fontsVersion={fontsVersion}
                onPlay={handlePlay}
                playingId={playingId}
                conversationId={conversationId}
                anchorId={anchorId}
                isFocused={focusedAnchorId === anchorId}
              />
            </div>
          );
        })}
      </div>
    ) : (
      <div className="space-y-4 sm:space-y-6">
        {messages.map((item, i) => {
          if (isResetSeparator(item)) {
            return (
              <ResetSeparatorRow
                key={`reset-${item.resetAt}-${i}`}
                resetAt={item.resetAt}
              />
            );
          }
          const anchorId = messageAnchorId(item, i);
          return (
            <MessageRow
              key={item.id ?? `msg-${i}-${item.created_at}-${item.role}`}
              msg={item}
              maxWidthClass={maxWidthClass}
              isNoOutput={isNoOutputMessage(item, noOutputBody)}
              onRetry={onRetry}
              containerWidthPx={containerWidthPx}
              fontsVersion={fontsVersion}
              onPlay={handlePlay}
              playingId={playingId}
              conversationId={conversationId}
              anchorId={anchorId}
              isFocused={focusedAnchorId === anchorId}
            />
          );
        })}
      </div>
    );

  // Reserve vertical space for the streaming bubble proportional to the
  // current text flow, preventing abrupt container-height jumps on each flush.
  // Throttled: recompute only when text grows by ≥ STREAMING_HEIGHT_THROTTLE_CHARS
  // since the last computation, cutting layout() calls by ~5× during streaming.
  const streamingHeightLenRef = useRef<number | null>(null);
  const streamingHeightCacheRef = useRef<number | undefined>(undefined);
  const streamingHeightFontVersionRef = useRef<number>(fontsVersion);
  // A structured turn streams its display answer as one final JSON chunk.
  const streamingReplyText = useMemo(
    () => assistantReplyText(streamingText),
    [streamingText],
  );

  const streamingBubbleMinHeight = useMemo(() => {
    if (!isStreaming || !streamingReplyText) {
      streamingHeightLenRef.current = null;
      streamingHeightCacheRef.current = undefined;
      streamingHeightFontVersionRef.current = fontsVersion;
      return undefined;
    }
    const len = streamingReplyText.length;
    const lastLen = streamingHeightLenRef.current;
    const fontChanged = streamingHeightFontVersionRef.current !== fontsVersion;
    if (
      !fontChanged &&
      lastLen !== null &&
      Math.abs(len - lastLen) < STREAMING_HEIGHT_THROTTLE_CHARS
    ) {
      return streamingHeightCacheRef.current;
    }
    streamingHeightLenRef.current = len;
    streamingHeightFontVersionRef.current = fontsVersion;
    const h = estimateStreamingHeight(streamingReplyText, containerWidthPx);
    streamingHeightCacheRef.current = h;
    return h;
  }, [isStreaming, streamingReplyText, containerWidthPx, fontsVersion]);

  return (
    <>
      {listContent}
      {isStreaming && (
        <div
          className={`min-w-0 transition-[min-height] duration-100 ${messages.length > 0 ? 'mt-7' : ''}`}
          style={
            streamingBubbleMinHeight !== undefined
              ? { minHeight: streamingBubbleMinHeight }
              : undefined
          }
        >
          {streamingText ? (
            <>
              <AssistantMarkdown
                body={streamingReplyText}
                cacheKey="streaming-message"
                streaming
              />
              <div className="mt-2 flex justify-end">
                <CopyRawMessageButton
                  rawText={streamingReplyText}
                  visualVariant="assistant"
                />
              </div>
            </>
          ) : (
            <ThinkingState lastUserMessage={lastUserMessage} />
          )}
        </div>
      )}
    </>
  );
});
