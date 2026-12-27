import { useCallback, useRef, useState } from 'react';
import type { ChatState } from './chat-state';
import { CHAT_STATES } from './chat-state';

export interface AuthModalState {
  authUrl: string | null;
  deviceCode: string | null;
  isManualToken: boolean;
}

export function useChatAuth(
  send: (msg: Record<string, unknown>) => void,
  setState: React.Dispatch<React.SetStateAction<ChatState>>
) {
  // Initial discovery may launch one sign-in. Status broadcasts can also
  // follow a failed attempt, explicit cancellation, logout or reauthentication.
  const authIntent = useRef<'initial' | 'active' | 'dismissed'>('initial');
  const [authModal, setAuthModal] = useState<AuthModalState>({
    authUrl: null,
    deviceCode: null,
    isManualToken: false,
  });

  const startAuth = useCallback(() => {
    authIntent.current = 'active';
    send({ action: 'initiate_auth' });
    setState(CHAT_STATES.AUTH_PENDING);
  }, [send, setState]);

  const reauthenticate = useCallback(() => {
    if (!window.confirm('This will clear your current authentication. Are you sure?')) return;
    authIntent.current = 'active';
    send({ action: 'reauthenticate' });
    setState(CHAT_STATES.AUTH_PENDING);
  }, [send, setState]);

  const logout = useCallback(() => {
    if (!window.confirm('This will log you out completely. Are you sure?')) return;
    authIntent.current = 'dismissed';
    send({ action: 'logout' });
    setState(CHAT_STATES.LOGGING_OUT);
  }, [send, setState]);

  const cancelAuth = useCallback(() => {
    setAuthModal({ authUrl: null, deviceCode: null, isManualToken: false });
    authIntent.current = 'dismissed';
    send({ action: 'cancel_auth' });
    setState(CHAT_STATES.UNAUTHENTICATED);
  }, [send, setState]);

  const submitAuthCode = useCallback(
    (code: string) => {
      send({ action: 'submit_auth_code', code: code.trim() });
    },
    [send]
  );

  return {
    authIntent,
    authModal,
    setAuthModal,
    startAuth,
    reauthenticate,
    logout,
    cancelAuth,
    submitAuthCode,
  };
}
