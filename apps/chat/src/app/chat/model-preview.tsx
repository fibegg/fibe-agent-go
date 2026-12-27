import { useI18n } from '../i18n';
import { modelPage } from './model-page';
import { useEffect, useRef, useState } from 'react';
import { API_PATH_UPLOADS_BY_FILENAME } from '@shared/api-paths';
import type { AttachmentMetadata } from '@shared/types';
import { apiRequest } from '../api-url';

const maxModelBytes = 20 * 1024 * 1024;

async function readModel(response: Response): Promise<ArrayBuffer> {
  if (!response.ok || Number(response.headers.get('content-length')) > maxModelBytes) {
    await response.body?.cancel();
    throw Error('Model unavailable');
  }
  // Content-Length is optional and may count compressed bytes. Stop the
  // download as soon as the decoded model exceeds the viewer's limit.
  const reader = response.body?.getReader();
  if (!reader) {
    const data = await response.arrayBuffer();
    if (data.byteLength > maxModelBytes) throw Error('Model too large');
    return data;
  }
  let buffer = new Uint8Array(0);
  let size = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      const next = size + value.byteLength;
      if (next > maxModelBytes) {
        await reader.cancel();
        throw Error('Model too large');
      }
      if (next > buffer.length) {
        const grown = new Uint8Array(Math.min(maxModelBytes, Math.max(next, buffer.length * 2)));
        grown.set(buffer);
        buffer = grown;
      }
      buffer.set(value, size);
      size = next;
    }
  } finally {
    reader.releaseLock();
  }
  return size === buffer.length ? buffer.buffer : buffer.buffer.slice(0, size);
}

export function ModelPreview({file, conversationId = 'default'}: {file: AttachmentMetadata; conversationId?: string}) {
  const { t, locale } = useI18n();
  const box = useRef<HTMLDivElement>(null);
  const [page, setPage] = useState('');
  const [failed, setFailed] = useState(false);
  const [visible, setVisible] = useState(false);
  const [expanded, setExpanded] = useState(false);
  const [retry, setRetry] = useState(0);
  const bytes = useRef<ArrayBuffer | null>(null);
  useEffect(() => {
    if (!box.current || !window.IntersectionObserver) { setVisible(true); return; }
    const observer = new IntersectionObserver(([entry]) => setVisible(entry.isIntersecting));
    observer.observe(box.current);
    return () => observer.disconnect();
  }, []);
  useEffect(() => {
    if (!visible) return;
    const controller = new AbortController();
    const { signal } = controller;
    setFailed(false);
    const url = API_PATH_UPLOADS_BY_FILENAME(file.storedFilename);
    Promise.all([
      import('./ModelPreview.html?raw'),
      apiRequest(url + '?conversationId=' + encodeURIComponent(conversationId), {signal, redirect:'error'}).then(readModel),
    ]).then(([html, data]) => {
      if (signal.aborted) return;
      bytes.current = data;
      setPage(modelPage(html.default, locale));
    }).catch(() => { if (!signal.aborted) setFailed(true); });
    return () => { controller.abort(); bytes.current = null; setPage(''); };
  }, [visible, file.storedFilename, conversationId, retry, locale]);

  return <div ref={box} className="relative overflow-hidden rounded-xl bg-muted" style={{height: expanded ? 'min(72vh,720px)' : 300}}>
    {page && <iframe title={file.caption || file.originalFilename} className="size-full border-0"
      name={Array.from(file.originalFilename.replace(/\.glb$/i, '').replace(/[^\p{L}\p{N} _-]/gu, '_')).slice(0, 100).join('') || 'model'}
      sandbox="allow-scripts allow-downloads" referrerPolicy="no-referrer" srcDoc={page}
      onLoad={event => {
        const data = bytes.current;
        if (data && event.currentTarget.contentWindow) {
          // A sandboxed document has an opaque origin. Send only the file, never the download URL.
          event.currentTarget.contentWindow.postMessage(data, '*', [data]);
          bytes.current = null;
        }
      }} />}
    {failed && <button className="absolute inset-0 underline" onClick={() => setRetry(n => n+1)}>{t('preview.retryModel')}</button>}
    {page && <button aria-label={t(expanded ? 'preview.collapseModel' : 'preview.expandModel')} className="absolute right-2 top-2 size-9 rounded-lg bg-background text-lg" onClick={()=>setExpanded(!expanded)}>{expanded ? '↙' : '↗'}</button>}
  </div>;
}
