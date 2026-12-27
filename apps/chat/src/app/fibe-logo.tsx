import { useT } from './i18n';
const FIBE_LOGO_SRC = './icon.svg';

export function FibeLogo({ className = '' }: { className?: string }) {
  const t = useT();
  return (
    <img
      src={FIBE_LOGO_SRC}
      alt={t('common.logo')}
      className={className}
    />
  );
}
