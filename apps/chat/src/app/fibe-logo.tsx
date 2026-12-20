const FIBE_LOGO_SRC = './icon.svg';

export function FibeLogo({ className = '' }: { className?: string }) {
  return (
    <img
      src={FIBE_LOGO_SRC}
      alt="Fibe Logo"
      className={className}
    />
  );
}
