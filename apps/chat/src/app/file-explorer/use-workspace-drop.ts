import { useCallback, useRef, useState } from 'react';
import { apiRequest } from '../api-url';

export interface UseWorkspaceDropOptions {
  /** API endpoint to POST files to, e.g. '/api/playgrounds/upload' */
  uploadUrl: string;
  targetDir?: string;
  onUploaded?: () => void;
  disabled?: boolean;
}

export interface UseWorkspaceDropResult {
  isDragOver: boolean;
  dragHandlers: {
    onDragEnter: (e: React.DragEvent) => void;
    onDragLeave: (e: React.DragEvent) => void;
    onDragOver: (e: React.DragEvent) => void;
    onDrop: (e: React.DragEvent) => void;
  };
}

/**
 * Manages drag-and-drop state and multipart uploads for a workspace panel
 * (Playground or AI workspace). Stops propagation so the global ChatLayout
 * drop handler does not also fire.
 */
export function useWorkspaceDrop({
  uploadUrl,
  targetDir = '',
  onUploaded,
  disabled = false,
}: UseWorkspaceDropOptions): UseWorkspaceDropResult {
  const [isDragOver, setIsDragOver] = useState(false);
  const dragCounterRef = useRef(0);

  const uploadFiles = useCallback(
    async (files: File[]) => {
      const url = new URL(uploadUrl, window.location.origin);
      if (targetDir) url.searchParams.set('dir', targetDir);
      const requestUrl = `${url.pathname}${url.search}`;

      const results = await Promise.allSettled(
        files.map(async (file) => {
          const formData = new FormData();
          formData.append('file', file, file.name);
          const res = await apiRequest(requestUrl, {
            method: 'POST',
            body: formData,
          });
          if (!res.ok) {
            console.error(
              `Workspace upload failed for ${file.name}: ${res.status}`,
            );
          }
          return res.ok;
        }),
      );

      const anySuccess = results.some((r) => r.status === 'fulfilled' && r.value);
      if (anySuccess) {
        onUploaded?.();
      }
    },
    [uploadUrl, targetDir, onUploaded],
  );

  const onDragEnter = useCallback(
    (e: React.DragEvent) => {
      e.preventDefault();
      e.stopPropagation();
      if (disabled) return;
      dragCounterRef.current += 1;
      if (e.dataTransfer.types.includes('Files')) {
        setIsDragOver(true);
      }
    },
    [disabled],
  );

  const onDragLeave = useCallback((e: React.DragEvent) => {
    e.preventDefault();
    e.stopPropagation();
    dragCounterRef.current -= 1;
    if (dragCounterRef.current <= 0) {
      dragCounterRef.current = 0;
      setIsDragOver(false);
    }
  }, []);

  const onDragOver = useCallback((e: React.DragEvent) => {
    e.preventDefault();
    e.stopPropagation();
    e.dataTransfer.dropEffect = 'copy';
  }, []);

  const onDrop = useCallback(
    (e: React.DragEvent) => {
      e.preventDefault();
      e.stopPropagation();
      dragCounterRef.current = 0;
      setIsDragOver(false);
      if (disabled) return;
      const files = Array.from(e.dataTransfer.files);
      if (!files.length) return;
      void uploadFiles(files);
    },
    [disabled, uploadFiles],
  );

  return {
    isDragOver,
    dragHandlers: { onDragEnter, onDragLeave, onDragOver, onDrop },
  };
}
