export interface FileCheckpoint {
  id: string;
  kind: 'turn' | 'manual' | 'restore';
  createdAt: string;
}

export interface CheckpointPreview {
  revision: string;
  files: {
    path: string;
    action: 'delete' | 'replace' | 'recreate' | 'blocked';
  }[];
}

export type CheckpointRequest = { conversationId: string; repo: string } & (
  | { action: 'list' }
  | { action: 'save' }
  | { action: 'preview'; id: string }
  | {
      action: 'restore';
      id: string;
      revision: string;
      files: string[];
      confirm: true;
    }
);
