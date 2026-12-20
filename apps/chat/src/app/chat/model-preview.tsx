import { useEffect, useRef, useState } from 'react';
import { API_PATH_UPLOADS_BY_FILENAME } from '@shared/api-paths';
import type { AttachmentMetadata } from '@shared/types';
import { apiRequest } from '../api-url';

export function ModelPreview({file, conversationId = 'default'}: {file: AttachmentMetadata; conversationId?: string}) {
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
      apiRequest(url + '?conversationId=' + encodeURIComponent(conversationId), {signal, redirect:'error'}).then(async response => {
        if (!response.ok || Number(response.headers.get('content-length')) > 20*1024*1024) throw Error();
        return response.arrayBuffer();
      }),
    ]).then(([html, data]) => {
      if (signal.aborted) return;
      bytes.current = data;
      setPage(html.default.replace('__FIBE_MODEL__', ''));
    }).catch(() => { if (!signal.aborted) setFailed(true); });
    return () => { controller.abort(); bytes.current = null; setPage(''); };
  }, [visible, file.storedFilename, conversationId, retry]);

  return <div ref={box} className="relative overflow-hidden rounded-xl bg-muted" style={{height: expanded ? 'min(72vh,720px)' : 300}}>
    {page && <iframe title={file.caption || file.originalFilename} className="size-full border-0"
      name={file.originalFilename.replace(/\.glb$/i, '').replace(/[^\p{L}\p{N} _-]/gu, '_').slice(0, 100) || 'model'}
      sandbox="allow-scripts allow-downloads" referrerPolicy="no-referrer" srcDoc={page}
      onLoad={event => {
        const data = bytes.current;
        if (data && event.currentTarget.contentWindow) {
          // A sandboxed document has an opaque origin. Send only the file, never the download URL.
          event.currentTarget.contentWindow.postMessage(data, '*', [data]);
          bytes.current = null;
        }
      }} />}
    {failed && <button className="absolute inset-0 underline" onClick={() => setRetry(n => n+1)}>Retry preview</button>}
    {page && <button aria-label={expanded ? 'Collapse model' : 'Expand model'} className="absolute right-2 top-2 size-9 rounded-lg bg-background text-lg" onClick={()=>setExpanded(!expanded)}>{expanded ? '↙' : '↗'}</button>}
  </div>;
}
