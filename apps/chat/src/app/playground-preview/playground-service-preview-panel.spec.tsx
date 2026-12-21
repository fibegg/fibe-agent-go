import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { PlaygroundServicePreviewPanel } from './playground-service-preview-panel';

vi.mock('./preview-diagnostics', () => ({
  fetchPreviewDiagnostics: vi.fn().mockResolvedValue({
    url: 'https://app.example.test',
    finalUrl: 'https://app.example.test',
    ok: true,
    reachable: true,
    displayable: true,
    redirects: [],
    issues: [],
  }),
}));

const services = [
  { id: 'app', name: 'app', url: 'https://app.example.test' },
  { id: 'admin', name: 'admin', url: 'https://admin.example.test' },
];

describe('PlaygroundServicePreviewPanel', () => {
  it('renders the selected service in an iframe', () => {
    render(<PlaygroundServicePreviewPanel services={services} initialServiceId="admin" onClose={vi.fn()} />);

    const frame = screen.getByTitle('admin preview') as HTMLIFrameElement;
    expect(frame.src).toBe('https://admin.example.test/');
  });

  it('switches between preview services', () => {
    render(<PlaygroundServicePreviewPanel services={services} initialServiceId="app" onClose={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: 'admin' }));

    const frame = screen.getByTitle('admin preview') as HTMLIFrameElement;
    expect(frame.src).toBe('https://admin.example.test/');
  });

  it('shows a placeholder when no services are available', () => {
    render(<PlaygroundServicePreviewPanel services={[]} loading={false} onClose={vi.fn()} />);

    expect(screen.getByText('No preview services')).toBeTruthy();
  });

  it('refreshes iframe and service metadata', () => {
    const onRefresh = vi.fn();
    render(<PlaygroundServicePreviewPanel services={services} onClose={vi.fn()} onRefresh={onRefresh} />);

    fireEvent.click(screen.getByRole('button', { name: 'Reload preview' }));

    expect(onRefresh).toHaveBeenCalled();
  });

  it('collapses HTTP warnings into the clickable header warning pill by default and expands details on click', async () => {
    const { fetchPreviewDiagnostics } = await import('./preview-diagnostics');
    vi.mocked(fetchPreviewDiagnostics).mockResolvedValueOnce({
      url: 'http://app.example.test',
      finalUrl: 'http://app.example.test',
      ok: true,
      reachable: true,
      displayable: true,
      redirects: [],
      issues: [
        {
          code: 'insecure_http',
          severity: 'warning',
          title: 'Preview uses HTTP',
          detail: 'Secure cookies may not be sent over plain HTTP.',
        },
      ],
    });

    render(
      <PlaygroundServicePreviewPanel
        services={[{ id: 'app', name: 'app', url: 'http://app.example.test' }]}
        onClose={vi.fn()}
      />,
    );

    const pill = await screen.findByRole('button', {
      name: 'Toggle preview diagnostics',
    });
    await screen.findByText('1 warning');
    expect(pill.getAttribute('aria-expanded')).toBe('false');
    expect(screen.queryByText('Preview uses HTTP')).toBeNull();

    fireEvent.click(pill);
    expect(pill.getAttribute('aria-expanded')).toBe('true');
    expect(screen.getByText('Preview uses HTTP')).toBeTruthy();

    fireEvent.click(pill);
    expect(screen.queryByText('Preview uses HTTP')).toBeNull();
  });
});
