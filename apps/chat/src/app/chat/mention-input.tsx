import { translate, useT } from '../i18n';
import { useCallback, useEffect, useRef } from 'react';
import { getFileIconInfo, type FileIconId } from '../file-extension-icons';
import { parseMessageBodyParts, pathDisplayName } from './mention-utils';
import { readDomFromEl, segmentsToStr, type ContentEditableSegment } from './contenteditable-serialize';
import { getClipboardTextForContentEditablePaste } from './use-chat-attachments';

type Segment = ContentEditableSegment;

function parseToSegments(str: string): Segment[] {
  if (!str) return [{ type: 'text', value: '' }];
  return parseMessageBodyParts(str).map((p) =>
    p.type === 'text' ? { type: 'text', value: p.content } : { type: 'mention', path: p.path }
  );
}

function getCaretOffset(root: Node, sel: Selection): number {
  if (!sel.anchorNode) return 0;
  // Measure the serialized draft before the caret. A mention is one token,
  // regardless of the visible label, SVG and controls inside its DOM node.
  const range = document.createRange();
  range.setStart(root, 0);
  range.setEnd(sel.anchorNode, sel.anchorOffset);
  const before = document.createElement('div');
  before.appendChild(range.cloneContents());
  return segmentsToStr(readDomFromEl(before)).length;
}

function setCaretOffset(root: HTMLElement, targetOffset: number): void {
  const sel = window.getSelection();
  if (!sel) return;
  let offset = 0;
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT | NodeFilter.SHOW_ELEMENT, {
    acceptNode: (node) => node.parentElement?.closest('[data-path]')
      ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT,
  });
  let node: Node | null = walker.nextNode();
  while (node) {
    let len = 0;
    if (node.nodeType === Node.TEXT_NODE) {
      len = (node.textContent ?? '').length;
    } else if (node.nodeType === Node.ELEMENT_NODE) {
      const el = node as HTMLElement;
      if (el.getAttribute?.('data-path')) len = ('@' + (el.getAttribute('data-path') ?? '')).length;
      else if (el.tagName === 'BR') len = 1;
    }
    if (offset + len >= targetOffset) {
      const range = document.createRange();
      if (node.nodeType === Node.TEXT_NODE) {
        const pos = Math.min(targetOffset - offset, len);
        range.setStart(node, pos);
        range.collapse(true);
      } else {
        range.setStartAfter(node);
        range.collapse(true);
      }
      sel.removeAllRanges();
      sel.addRange(range);
      return;
    }
    offset += len;
    node = walker.nextNode();
  }
  const range = document.createRange();
  range.selectNodeContents(root);
  range.collapse(false);
  sel.removeAllRanges();
  sel.addRange(range);
}

const CHIP_CLASS =
  'group relative inline-flex items-center gap-1.5 rounded-md pl-1.5 pr-2 py-0.5 text-xs font-medium bg-muted/80 border border-border-subtle text-foreground shrink-0';

const CHIP_ICON_SVG: Record<FileIconId, string> = {
  folder:
    '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/></svg>',
  file: '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/></svg>',
  'file-text':
    '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/><path d="M10 9H8"/><path d="M16 13H8"/><path d="M16 17H8"/></svg>',
  'file-code':
    '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/><path d="m10 13-2 2 2 2"/><path d="m14 17 2-2-2-2"/></svg>',
  'file-json':
    '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/><path d="M10 12a1 1 0 0 0-1 1v1a1 1 0 0 0 1 1h4a1 1 0 0 0 1-1v-1a1 1 0 0 0-1-1"/><path d="M10 9a1 1 0 0 1 1-1h2a1 1 0 0 1 1 1v1a1 1 0 0 1-1 1h-2a1 1 0 0 1-1-1Z"/></svg>',
  'file-config':
    '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12.22 2h-.44a2 2 0 0 0-2 2v.18a2 2 0 0 1-1 1.73l-.43.25a2 2 0 0 1-2 0l-.15-.08a2 2 0 0 0-2.73.73l-.22.38a2 2 0 0 0 .73 2.73l.15.1a2 2 0 0 1 1 1.72v.51a2 2 0 0 1-1 1.74l-.15.09a2 2 0 0 0-.73 2.73l.22.38a2 2 0 0 0 2.73.73l.15-.08a2 2 0 0 1 2 0l.43.25a2 2 0 0 1 1 1.73V20a2 2 0 0 0 2 2h.44a2 2 0 0 0 2-2v-.18a2 2 0 0 1 1-1.73l.43-.25a2 2 0 0 1 2 0l.15.08a2 2 0 0 0 2.73-.73l.22-.39a2 2 0 0 0-.73-2.73l-.15-.08a2 2 0 0 1-1-1.74v-.5a2 2 0 0 1 1-1.74l.15-.09a2 2 0 0 0 .73-2.73l-.22-.38a2 2 0 0 0-2.73-.73l-.15.08a2 2 0 0 1-2 0l-.43-.25a2 2 0 0 1-1-1.73V4a2 2 0 0 0-2-2z"/><circle cx="12" cy="12" r="3"/></svg>',
  'file-data':
    '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><ellipse cx="12" cy="5" rx="9" ry="3"/><path d="M3 5v14c0 1.66 4 3 9 3s9-1.34 9-3V5"/><path d="M3 12c0 1.66 4 3 9 3s9-1.34 9-3"/></svg>',
  image:
    '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect width="18" height="18" x="3" y="3" rx="2" ry="2"/><circle cx="9" cy="9" r="2"/><path d="m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21"/></svg>',
};

function buildChipSpan(path: string, onRemove: () => void): HTMLSpanElement {
  const span = document.createElement('span');
  span.contentEditable = 'false';
  span.setAttribute('data-path', path);
  span.className = CHIP_CLASS;
  span.title = path;
  const { iconId, colorClass } = getFileIconInfo(path);
  const icon = document.createElement('span');
  icon.setAttribute('aria-hidden', 'true');
  icon.className = `chip-icon shrink-0 flex items-center [&_svg]:shrink-0 ${colorClass}`;
  icon.innerHTML = CHIP_ICON_SVG[iconId];
  const label = document.createElement('span');
  label.className = 'truncate max-w-[100px] sm:max-w-[120px]';
  label.textContent = pathDisplayName(path);
  const removeBtn = document.createElement('button');
  removeBtn.type = 'button';
  removeBtn.className =
    'absolute top-1/2 -translate-y-1/2 right-[5px] opacity-0 group-hover:opacity-100 size-4 rounded-full flex items-center justify-center hover:bg-muted transition-opacity';
  removeBtn.setAttribute('aria-label', translate('common.remove'));
  removeBtn.innerHTML =
    '<svg xmlns="http://www.w3.org/2000/svg" width="8" height="8" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><line x1="18" y1="6" x2="6" y2="18"/><line x1="6" y1="6" x2="18" y2="18"/></svg>';
  removeBtn.onclick = (e) => {
    e.preventDefault();
    e.stopPropagation();
    onRemove();
  };
  span.appendChild(icon);
  span.appendChild(label);
  span.appendChild(removeBtn);
  return span;
}

export function MentionInput({
  value,
  onChange,
  onCursorChange,
  onValueAndCursor,
  placeholder,
  disabled,
  onKeyDown,
  onPaste,
  id,
  className,
  inputRef,
}: {
  value: string;
  onChange: (value: string) => void;
  onCursorChange?: (offset: number) => void;
  onValueAndCursor?: (value: string, cursorOffset: number) => void;
  placeholder?: string;
  disabled?: boolean;
  onKeyDown?: (e: React.KeyboardEvent) => void;
  onPaste?: (e: React.ClipboardEvent) => void;
  id?: string;
  className?: string;
  inputRef?: React.RefObject<HTMLDivElement | null>;
}) {
  const divRef = useRef<HTMLDivElement>(null);
  const ref = inputRef ?? divRef;
  const t = useT();
  // Updating the button labels in place preserves the selection in the editor.
  useEffect(() => {
    ref.current?.querySelectorAll('span[data-path] button').forEach(button => {
      button.setAttribute('aria-label', t('common.remove'));
    });
  }, [ref, t]);
  const lastSyncedValueRef = useRef<string | null>(null);
  const savedCaretRef = useRef<number | null>(null);

  useEffect(() => {
    const el = ref.current;
    if (!el || value === lastSyncedValueRef.current) return;
    lastSyncedValueRef.current = value;
    const segments = parseToSegments(value);
    el.innerHTML = '';
    const isEmpty = segments.length === 1 && segments[0]?.type === 'text' && segments[0].value === '';
    if (!isEmpty) {
      for (const s of segments) {
        if (s.type === 'text') {
          const parts = s.value.split('\n');
          for (let i = 0; i < parts.length; i++) {
            if (i > 0) el.appendChild(document.createElement('br'));
            if (parts[i].length > 0) el.appendChild(document.createTextNode(parts[i]));
          }
        } else {
          const chip = buildChipSpan(s.path, () => {
            const root = ref.current;
            if (!root?.contains(chip)) return;
            chip.remove();
            onChange(segmentsToStr(readDomFromEl(root)));
          });
          el.appendChild(chip);
        }
      }
    }
    const totalLen = segmentsToStr(segments).length;
    if (savedCaretRef.current !== null) {
      setCaretOffset(el, Math.min(savedCaretRef.current, totalLen));
      savedCaretRef.current = null;
    } else {
      setCaretOffset(el, totalLen);
    }
    onCursorChange?.(totalLen);
  }, [value, onCursorChange, onChange, ref]);

  const readDomToSegments = useCallback((): Segment[] => {
    const el = ref.current;
    if (!el) return [];
    return readDomFromEl(el);
  }, [ref]);

  const handleInput = useCallback(() => {
    const next = readDomToSegments();
    const str = segmentsToStr(next);
    const sel = window.getSelection();
    const offset = sel && ref.current?.contains(sel.anchorNode) ? getCaretOffset(ref.current, sel) : str.length;
    if (str !== lastSyncedValueRef.current) {
      savedCaretRef.current = sel && ref.current?.contains(sel.anchorNode) ? offset : null;
      lastSyncedValueRef.current = str;
      onChange(str);
    }
    if (onValueAndCursor) {
      onValueAndCursor(str, offset);
    } else {
      onCursorChange?.(offset);
    }
  }, [readDomToSegments, onChange, onCursorChange, onValueAndCursor, ref]);

  const handleSelect = useCallback(() => {
    const sel = window.getSelection();
    if (sel && ref.current?.contains(sel.anchorNode)) {
      onCursorChange?.(getCaretOffset(ref.current, sel));
    }
  }, [onCursorChange, ref]);

  const handlePaste = useCallback(
    (e: React.ClipboardEvent) => {
      const text = getClipboardTextForContentEditablePaste(e.clipboardData);
      if (text === null) {
        onPaste?.(e);
        return;
      }
      const root = ref.current;
      const sel = window.getSelection();
      if (!root || !sel?.rangeCount || !sel.anchorNode || !root.contains(sel.anchorNode)) {
        onPaste?.(e);
        return;
      }
      e.preventDefault();
      e.stopPropagation();
      document.execCommand('insertText', false, text);
      handleInput();
    },
    [onPaste, handleInput, ref]
  );

  const removeChip = useCallback(
    (chip: HTMLElement) => {
      const root = ref.current;
      if (!root?.contains(chip)) return;
      const range = document.createRange();
      range.setStart(root, 0);
      range.setEndBefore(chip);
      const before = document.createElement('div');
      before.appendChild(range.cloneContents());
      const offset = segmentsToStr(readDomFromEl(before)).length;
      chip.remove();
      const newVal = segmentsToStr(readDomFromEl(root));
      savedCaretRef.current = offset;
      if (onValueAndCursor) {
        onValueAndCursor(newVal, offset);
      } else {
        lastSyncedValueRef.current = newVal;
        onChange(newVal);
        onCursorChange?.(offset);
      }
    },
    [onChange, onCursorChange, onValueAndCursor, ref]
  );

  const handleKeyDown = useCallback(
    (e: React.KeyboardEvent) => {
      if (e.key === 'Backspace' && ref.current) {
        const sel = window.getSelection();
        if (!sel || !ref.current.contains(sel.anchorNode)) {
          onKeyDown?.(e);
          return;
        }
        const root = ref.current;
        let node: Node | null = sel.anchorNode;
        while (node && node !== root) {
          if (node.nodeType === Node.ELEMENT_NODE) {
            const path = (node as HTMLElement).getAttribute('data-path');
            if (path) {
              removeChip(node as HTMLElement);
              e.preventDefault();
              e.stopPropagation();
              return;
            }
          }
          node = node.parentNode;
        }
        if (sel.anchorNode === root && sel.anchorOffset > 0) {
          const prevChild = root.childNodes[sel.anchorOffset - 1];
          if (prevChild?.nodeType === Node.ELEMENT_NODE) {
            const el = prevChild as HTMLElement;
            const path = el.getAttribute('data-path');
            if (path) {
              removeChip(el);
              e.preventDefault();
              e.stopPropagation();
              return;
            }
          }
        }
        if (sel.anchorOffset !== 0) {
          onKeyDown?.(e);
          return;
        }
        node = sel.anchorNode;
        while (node && node !== root) {
          const prev = node.previousSibling;
          if (prev && prev.nodeType === Node.ELEMENT_NODE) {
            const el = prev as HTMLElement;
            const path = el.getAttribute('data-path');
            if (path) {
              removeChip(el);
              e.preventDefault();
              e.stopPropagation();
              return;
            }
          }
          node = node.parentNode;
        }
      }
      onKeyDown?.(e);
    },
    [onKeyDown, ref, removeChip]
  );

  return (
    <div
      ref={ref}
      id={id}
      contentEditable={!disabled}
      suppressContentEditableWarning
      role="textbox"
      aria-multiline="true"
      aria-label={placeholder}
      data-placeholder={placeholder}
      enterKeyHint="enter"
      className={`min-h-10 max-h-[min(12rem,28dvh)] overflow-y-auto py-2 outline-none resize-none text-[16px] sm:text-[15px] leading-6 text-foreground [overflow-wrap:anywhere] [&:empty]:before:content-[attr(data-placeholder)] [&:empty]:before:text-muted-foreground [&:empty]:before:block [&:empty]:before:max-w-full [&:empty]:before:overflow-hidden [&:empty]:before:whitespace-nowrap [&:empty]:before:text-ellipsis ${className ?? ''}`}
      onInput={handleInput}
      onSelect={handleSelect}
      onKeyDown={handleKeyDown}
      onPaste={handlePaste}
    />
  );
}
