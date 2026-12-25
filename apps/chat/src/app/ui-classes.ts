export const INPUT =
  'rounded-md border border-border text-foreground placeholder-muted-foreground focus:outline-none focus:ring-2 focus:ring-primary/20 dark:focus:ring-primary/30';
export const INPUT_BG = 'bg-input-background dark:bg-input';
export const INPUT_FOCUS_BORDER =
  'focus:border-primary dark:focus:border-primary';

export const INPUT_SEARCH =
  'h-8 w-full pl-8 pr-8 text-xs rounded-md ' +
  INPUT_BG +
  ' border border-border ' +
  INPUT_FOCUS_BORDER +
  ' ' +
  INPUT +
  ' transition-all duration-200';

export const INPUT_SM =
  'w-28 sm:w-32 h-7 sm:h-8 px-2.5 rounded-md text-[10px] sm:text-xs ' +
  INPUT_BG +
  ' border border-border-subtle ' +
  INPUT +
  ' focus:border-primary/50 dark:focus:border-primary focus:ring-2 focus:ring-primary/20 dark:focus:ring-primary/30';

export const BUTTON_ICON_MUTED =
  'rounded-md flex items-center justify-center text-muted-foreground hover:bg-muted/50 hover:text-foreground';
export const BUTTON_ICON_ACCENT =
  'rounded-md flex items-center justify-center text-primary hover:bg-primary/10 transition-colors';
export const BUTTON_ICON_ACCENT_SM =
  'size-8 sm:size-9 flex items-center justify-center rounded-md text-primary hover:bg-primary/10 transition-colors';

export const BUTTON_GHOST_ACCENT =
  'rounded-md px-2 py-1.5 h-7 text-xs text-muted-foreground hover:bg-primary/10 hover:text-primary disabled:opacity-50 flex items-center gap-1.5';

export const SEARCH_ICON_POSITION =
  'absolute left-2.5 top-1/2 -translate-y-1/2 size-3.5 text-muted-foreground pointer-events-none';
export const CLEAR_BUTTON_POSITION =
  'absolute right-2.5 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground';
export const SEARCH_ROW_WRAPPER = 'relative h-8 mt-2';
export const HEADER_FIRST_ROW = 'min-h-9 overflow-hidden flex-shrink-0';
export const HEADER_BORDER = 'border-border';
export const HEADER_PADDING = 'px-3 py-2';

export const FLEX_ROW_CENTER = 'flex items-center gap-2 min-w-0';
export const FLEX_ROW_CENTER_WRAP =
  'flex items-center justify-between gap-2 flex-wrap min-w-0';

export const ACTIVITY_BLOCK_BASE = 'px-3 py-1.5 flex flex-col gap-0.5';
export const ACTIVITY_BLOCK_VARIANTS = {
  stream_start: 'rounded-lg border border-blue-500/30 bg-blue-500/10',
  reasoning: 'rounded-lg border border-primary/30 bg-primary/10',
  step: 'rounded-lg border border-zinc-500/20 bg-zinc-500/10',
  tool_call: '',
  file_created: 'rounded-lg border border-green-500/30 bg-green-500/10',
  task_complete: 'rounded-lg border border-green-500/30 bg-green-500/10',
  default: 'rounded-lg border border-border bg-primary/5',
} as const;

export const ACTIVITY_ICON_COLOR: Record<string, string> = {
  file_created: 'text-green-500',
  tool_call: 'text-amber-500',
  stream_start: 'text-blue-400',
  default: 'text-primary',
};

export const ACTIVITY_LABEL =
  'text-[10px] font-semibold uppercase tracking-wide text-foreground/90 truncate';
export const ACTIVITY_TIMESTAMP = 'text-[9px] text-muted-foreground shrink-0';
export const ACTIVITY_BODY = 'text-xs text-foreground/90 break-words';
export const ACTIVITY_MONO =
  'text-xs text-foreground/90 whitespace-pre-wrap font-mono leading-relaxed break-words';

export const BADGE_CARD =
  'shrink-0 text-xs bg-card border border-border h-auto py-1 px-2 rounded-md truncate max-w-[120px]';

export const AVATAR_USER =
  'size-7 sm:size-8 rounded-full bg-muted flex items-center justify-center text-foreground ring-2 ring-background';

export const BUBBLE_USER =
  'rounded-[18px] [overflow-wrap:anywhere] bg-user-bubble-from px-3 py-2 text-user-bubble-foreground sm:px-4 sm:py-3';

export const PROSE_MESSAGE =
  'markdown-body prose prose-sm max-w-none min-w-0 dark:prose-invert text-[15px] leading-[1.6] [overflow-wrap:anywhere]';

export const SIDEBAR_PANEL =
  'relative h-full flex flex-col flex-shrink-0 bg-card border-l border-border transition-all duration-300';
export const SIDEBAR_HEADER = `border-b ${HEADER_BORDER} shrink-0 ${HEADER_PADDING}`;
export const CARD_HEADER = `border-b ${HEADER_BORDER} bg-card shrink-0 ${HEADER_PADDING}`;

export const MODAL_OVERLAY =
  'fixed inset-0 z-50 flex items-center justify-center p-4 bg-black/40 dark:bg-black/50 ';
export const MODAL_OVERLAY_DARK = 'fixed inset-0 z-50 bg-black/60 ';
export const MOBILE_SHEET_PANEL =
  'fixed top-0 bottom-0 z-50 w-[85vw] sm:w-[400px] max-w-full flex flex-col pb-[var(--sab)] lg:hidden';
export const MODAL_OVERLAY_CENTER =
  'fixed inset-0 z-[100] flex items-center justify-center p-4 bg-black/60 ';

export const LOGO_ICON_BOX =
  'size-10 rounded-md bg-primary flex items-center justify-center shadow-sm shrink-0';

export const SESSION_STATS_PANEL =
  'rounded-lg border border-border bg-primary/5 overflow-hidden shrink-0';
export const SESSION_STATS_HEADING =
  'flex items-center gap-1.5 text-xs font-semibold px-3 py-2 text-primary dark:text-primary border-b border-border';

export const MODEL_OPTION_SELECTED =
  'bg-primary text-primary-foreground shadow ';
export const MODEL_OPTION_UNSELECTED =
  'bg-input-bg border border-border-subtle text-muted-foreground hover:bg-primary/10 hover:text-primary hover:border-primary/30';

export const TREE_NODE_SELECTED = 'bg-primary/10 text-primary';
export const TREE_NODE_BASE =
  'w-full flex items-center gap-1.5 px-2 py-1 text-left text-xs rounded-md cursor-pointer transition-all focus:outline-none focus:ring-1 focus:ring-primary/30';

export const CLOSE_BUTTON_SIZE = 'size-8';

export const SETTINGS_CLOSE_BUTTON =
  'size-8 rounded-md flex items-center justify-center text-muted-foreground hover:text-primary hover:bg-primary/10';
export const MODAL_CARD =
  'rounded-lg bg-card border border-border shadow-[var(--shadow-elevated)] overflow-hidden animate-modal-enter';
export const BUTTON_OUTLINE_ACCENT =
  'rounded-lg border border-border text-sm font-medium text-foreground hover:bg-primary/10 hover:text-primary hover:border-primary/30 transition-colors flex items-center gap-2 w-full px-4 py-2.5';
export const BUTTON_DESTRUCTIVE_GHOST =
  'rounded-lg bg-destructive/10 text-destructive hover:bg-destructive/20 text-sm font-medium transition-colors flex items-center gap-2 w-full px-4 py-2.5';
export const INPUT_ROUNDED =
  'rounded-md bg-input-background dark:bg-input border border-border text-foreground placeholder-muted-foreground focus:border-primary dark:focus:border-primary focus:ring-2 focus:ring-primary/20 dark:focus:ring-primary/30 outline-none transition-shadow w-full px-3 py-2.5';
export const BUTTON_PRIMARY_ROUNDED =
  'rounded-md bg-primary text-primary-foreground text-sm font-medium shadow-sm transition-opacity flex items-center gap-2 px-4 py-2.5';

export const RIGHT_DRAWER_OVERLAY = 'fixed inset-0 z-[240] bg-black/60 ';

export const RIGHT_DRAWER_PANEL =
  'fixed top-0 bottom-0 right-0 z-[250] flex flex-col bg-background border-l border-border shadow-2xl shadow-black/40 will-change-transform';
