export const API_PATHS = {
  AUTH_LOGIN: '/api/auth/login',
  MESSAGES: '/api/messages',
  MODEL_OPTIONS: '/api/model-options',
  REFRESH_MODEL_OPTIONS: '/api/model-options/refresh',
  RUNTIME_CONFIG: '/api/runtime-config',
  DATA_PRIVACY: '/api/data-privacy',
  DATA_PRIVACY_EXPORT: '/api/data-privacy/export',
  UPLOADS: '/api/uploads',
  PLAYGROUNDS: '/api/playgrounds',
  PLAYGROUNDS_FILE: '/api/playgrounds/file',
  PLAYGROUNDS_FILE_RAW: '/api/playgrounds/file/raw',
  PLAYGROUNDS_STATS: '/api/playgrounds/stats',
  PLAYGROUNDS_URLS: '/api/playgrounds/urls',
  PLAYGROUNDS_REPOS: '/api/playgrounds/repos',
  PLAYGROUNDS_PREVIEW_DIAGNOSTICS: '/api/playgrounds/preview-diagnostics',
  PLAYGROUNDS_CHECKPOINTS: '/api/playgrounds/checkpoints',
  PLAYGROUNDS_DIFF: '/api/playgrounds/diff',
  AGENT_FILES: '/api/agent-files',
  AGENT_FILES_FILE: '/api/agent-files/file',
  AGENT_FILES_FILE_RAW: '/api/agent-files/file/raw',
  AGENT_FILES_STATS: '/api/agent-files/stats',
  AGENT_FILES_UPLOAD: '/api/agent-files/upload',
  PLAYGROUNDS_UPLOAD: '/api/playgrounds/upload',
  ACTIVITIES: '/api/activities',
  ACTIVITIES_BY_ENTRY: '/api/activities/by-entry',
  INIT_STATUS: '/api/init-status',
  FIBE_SYNC_SETTINGS: '/api/fibe-sync-settings',
  PROVIDER_TRAFFIC: '/api/provider-traffic',
  PROVIDER_USAGE: '/api/provider-usage',
  PROVIDER_USAGE_REFRESH: '/api/provider-usage/refresh',
  AGENT_SEND_MESSAGE: '/api/agent/send-message',
  PLAYGROUNDS_BROWSE: '/api/playgrounds/browse',
  PLAYGROUNDS_LINK: '/api/playgrounds/link',
  PLAYGROUNDS_UNLINK: '/api/playgrounds/unlink',
  PLAYGROUNDS_CURRENT: '/api/playgrounds/current',
} as const;

export const API_PATH_UPLOADS_BY_FILENAME = (filename: string) =>
  `${API_PATHS.UPLOADS}/${encodeURIComponent(filename)}`;

export const API_PATH_CONVERSATION_MESSAGES = (conversationId: string) =>
  `/api/conversations/${encodeURIComponent(conversationId)}/messages`;

export const API_PATH_CONVERSATION_ACTIVITIES = (conversationId: string) =>
  `/api/conversations/${encodeURIComponent(conversationId)}/activities`;
