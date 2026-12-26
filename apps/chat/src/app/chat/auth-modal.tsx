import { useState } from 'react';
import type { AuthModalState } from './use-chat-auth';
import {
  BUTTON_ICON_MUTED,
  BUTTON_PRIMARY_ROUNDED,
  INPUT_ROUNDED,
  MODAL_OVERLAY_CENTER,
} from '../ui-classes';
import { useT } from '../i18n';
import { copyTextToClipboard } from '../browser-compat';

interface AuthModalProps {
  open: boolean;
  authModal: AuthModalState;
  onClose: () => void;
  onSubmitCode: (code: string) => void;
}

export function AuthModal({ open, ...props }: AuthModalProps) {
  // Closing a challenge must also discard its input and pending-submit state.
  return open ? <AuthChallenge {...props} /> : null;
}

function AuthChallenge({
  authModal,
  onClose,
  onSubmitCode,
}: Omit<AuthModalProps, 'open'>) {
  const t = useT();
  const [code, setCode] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [copied, setCopied] = useState(false);

  const showUrl = authModal.authUrl && !authModal.isManualToken;
  const isDeviceCode = Boolean(
    authModal.deviceCode && !authModal.isManualToken,
  );
  const isWaitingForUrl =
    !authModal.isManualToken && !authModal.authUrl && !authModal.deviceCode;
  const codeLabel = authModal.isManualToken
    ? t('auth.apiToken')
    : isDeviceCode
      ? t('auth.deviceCode')
      : t('auth.authorizationCode');
  const codeValue = isDeviceCode ? (authModal.deviceCode ?? '') : code;
  const readOnly = isDeviceCode;
  const showSubmit = !isDeviceCode;

  const handleSubmit = () => {
    const value = codeValue.trim();
    if (submitting || (!value && !readOnly)) return;
    setSubmitting(true);
    onSubmitCode(value);
    setCode('');
    /* Keep submitting=true until modal closes via auth_success */
  };

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Enter' && !e.shiftKey && showSubmit) {
      e.preventDefault();
      handleSubmit();
    }
  };

  const handleCopyDeviceCode = async () => {
    const text = authModal.deviceCode ?? '';
    if (!text) return;
    if (await copyTextToClipboard(text)) {
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    }
  };

  return (
    <div className={MODAL_OVERLAY_CENTER} onClick={onClose}>
      <div
        className="border border-border rounded-2xl shadow-card overflow-hidden w-full max-w-lg"
        style={{ backgroundColor: 'var(--card)' }}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-center justify-between p-4 sm:p-5 border-b border-border-subtle bg-card">
          <h3 className="text-base sm:text-lg font-semibold text-card-foreground flex items-center gap-2">
            <span className="p-1.5 rounded-lg bg-primary/10 border border-primary/20">
              <KeyIcon className="size-4 text-primary" />
            </span>
            {t('auth.connect')}
          </h3>
          <button
            type="button"
            onClick={onClose}
            className={`${BUTTON_ICON_MUTED} size-8`}
            aria-label={t('common.close')}
          >
            &times;
          </button>
        </div>
        <div className="p-4 sm:p-5 space-y-4">
          {isWaitingForUrl && (
            <div className="flex flex-col items-center gap-3 py-4 text-center">
              <span className="size-7 border-2 border-primary/30 border-t-primary rounded-full animate-spin" />
              <p className="text-sm font-medium text-foreground">
                {t('auth.waitingForUrl')}
              </p>
              <p className="text-xs text-muted-foreground max-w-xs">
                {t('auth.generatingUrl')}
              </p>
            </div>
          )}
          {showUrl && (
            <div className="space-y-2">
              <p className="text-xs sm:text-sm text-muted-foreground">
                {t('auth.description')}
              </p>
              <a
                href={authModal.authUrl ?? '#'}
                target="_blank"
                rel="noopener noreferrer"
                className={`${BUTTON_PRIMARY_ROUNDED} inline-flex`}
              >
                <ExternalIcon className="size-3.5" />
                {t('auth.openUrl')}
              </a>
            </div>
          )}
          {showUrl && (authModal.deviceCode || authModal.isManualToken) && (
            <div className="border-t border-border-subtle pt-4" />
          )}
          {!isWaitingForUrl && (
            <div className="space-y-2">
              <label
                htmlFor="auth-code"
                className="block text-xs sm:text-sm font-medium text-foreground"
              >
                {codeLabel}
              </label>
              {authModal.isManualToken && (
                <p className="text-[11px] sm:text-xs text-muted-foreground leading-relaxed">
                  {t('auth.manualHelp')}
                </p>
              )}
              <div className="relative">
                <input
                  id="auth-code"
                  type={authModal.isManualToken ? 'password' : 'text'}
                  value={codeValue}
                  readOnly={readOnly}
                  onChange={(e) => setCode(e.target.value)}
                  onKeyDown={handleKeyDown}
                  placeholder={
                    authModal.isManualToken
                      ? t('auth.tokenPlaceholder')
                      : t('auth.codePlaceholder')
                  }
                  className={INPUT_ROUNDED}
                  autoComplete="off"
                  autoFocus
                />
                {isDeviceCode && (
                  <button
                    type="button"
                    onClick={handleCopyDeviceCode}
                    className="absolute right-2 top-1/2 -translate-y-1/2 px-2 py-1 rounded-md text-[10px] font-medium bg-primary/10 text-primary hover:bg-primary/20 transition-colors"
                    title={t('auth.copyDeviceCode')}
                  >
                    {copied ? `✓ ${t('common.copied')}` : t('common.copy')}
                  </button>
                )}
              </div>
              {showSubmit && (
                <button
                  type="button"
                  onClick={handleSubmit}
                  disabled={submitting}
                  className={`${BUTTON_PRIMARY_ROUNDED} w-full disabled:opacity-50`}
                >
                  {submitting ? (
                    <span className="flex items-center justify-center gap-2">
                      <span className="size-3.5 border-2 border-white/30 border-t-white rounded-full animate-spin" />
                      {t('auth.connecting')}
                    </span>
                  ) : (
                    t('common.submit')
                  )}
                </button>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

function KeyIcon({ className }: { className?: string }) {
  return (
    <svg
      className={className}
      fill="none"
      stroke="currentColor"
      viewBox="0 0 24 24"
    >
      <path
        strokeLinecap="round"
        strokeLinejoin="round"
        strokeWidth={2}
        d="M15 7a2 2 0 012 2m4 0a6 6 0 01-7.743 5.743L11 17H9v2H7v2H4a1 1 0 01-1-1v-2.586a1 1 0 01.293-.707l5.964-5.964A6 6 0 1121 9z"
      />
    </svg>
  );
}

function ExternalIcon({ className }: { className?: string }) {
  return (
    <svg
      className={className}
      fill="none"
      stroke="currentColor"
      viewBox="0 0 24 24"
    >
      <path
        strokeLinecap="round"
        strokeLinejoin="round"
        strokeWidth={2}
        d="M10 6H6a2 2 0 00-2 2v10a2 2 0 002 2h10a2 2 0 002-2v-4M14 4h6m0 0v6m0-6L10 14"
      />
    </svg>
  );
}
