export interface StoredStoryEntry {
  id: string;
  type: string;
  message: string;
  timestamp: string;
  details?: string;
  command?: string;
  path?: string;
}

export interface TokenUsage {
  inputTokens: number;
  outputTokens: number;
}

export interface PlanStep {
  text: string;
  status: 'pending' | 'in_progress' | 'completed' | 'cancelled';
}

export interface ToolActivity {
  id: string;
  name: string;
  status: 'running' | 'completed' | 'failed';
  query?: string;
  diff?: string;
  command?: string;
  path?: string;
  output?: string;
  exitCode?: number;
  durationMs?: number;
  parentId?: string;
  role?: string;
  model?: string;
}

export interface TurnProgress {
  plan: PlanStep[];
  tools: ToolActivity[];
}

export interface StoredActivityEntry {
  id: string;
  created_at: string;
  story: StoredStoryEntry[];
  progress?: TurnProgress;
  usage?: TokenUsage;
}

export interface AttachmentMetadata {
  caption?: string;
  storedFilename: string;
  originalFilename: string;
  mediaType?: string;
  size?: number;
  kind: 'image' | 'document';
}

export interface FormQuestion {
  id: string;
  header?: string;
  prompt: string;
  options: { label: string; description?: string }[];
  multiSelect: boolean;
  allowCustomText: boolean;
}

export type PromptAnswer = { answer?: string; confirmed?: boolean; answers?: string[][]; skipped?: boolean };

export type PendingPrompt = {
  promptId: string;
  questionId: string;
  conversationId?: string;
} & ({ kind: 'question'; question: string; placeholder: string; suggestions?: string[]; questions?: FormQuestion[] } | {
  kind: 'confirmation'; message: string; confirmLabel: string; cancelLabel: string;
});

export type ProviderUsageKind =
  | 'subscription'
  | 'prepaid_balance'
  | 'api_key_usage'
  | 'status_only';

export type ProviderUsageStatus =
  | 'healthy'
  | 'warning'
  | 'exhausted'
  | 'auth_required'
  | 'unknown';

export type ProviderUsageWindowStatus = 'allowed' | 'allowed_warning' | 'rejected';

export interface ProviderUsageWindow {
  id: 'five_hour' | 'daily' | 'seven_day' | `window_${number}m`;
  label: string;
  window_seconds: number;
  used_percent: number;
  remaining_percent: number;
  resets_at: string | null;
  status: ProviderUsageWindowStatus;
}

export interface ProviderUsageBalance {
  currency: 'USD' | 'CNY';
  remaining: number | null;
  limit: number | null;
  used: number | null;
  granted: number | null;
  topped_up: number | null;
  unlimited: boolean;
  is_free_tier: boolean;
  is_available?: boolean;
  resets_at: string | null;
}

export interface ProviderSessionUsage {
  input_tokens: number;
  output_tokens: number;
  cached_input_tokens: number;
  total_cost_usd: number | null;
}

export interface ProviderUsageSnapshot {
  schema_version: 1;
  kind: ProviderUsageKind;
  provider: string;
  subprovider: string | null;
  auth_mode: 'oauth' | 'api_key' | 'unknown';
  plan_label: string | null;
  status: ProviderUsageStatus;
  primary_window_id: ProviderUsageWindow['id'] | null;
  windows: ProviderUsageWindow[];
  overage_status: ProviderUsageWindowStatus | null;
  using_overage: boolean;
  balance: ProviderUsageBalance | null;
  session_usage: ProviderSessionUsage | null;
  quota_error: string | null;
  source: string;
  observed_at: string;
  refreshable: boolean;
}

export interface RuntimeStatusResponse {
  authenticated: boolean;
  isProcessing: boolean;
  queueCount: number;
  lastError?: string;
  providerUsage?: ProviderUsageSnapshot | null;
}
