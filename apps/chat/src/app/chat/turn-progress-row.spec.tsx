import { render, screen, fireEvent } from '@testing-library/react';
import { expect, it } from 'vitest';
import { TurnProgressRow } from './turn-progress-row';

it('keeps command results behind a disclosure and stops running indicators when a turn ends', () => {
  const { rerender } = render(
    <TurnProgressRow progress={{ plan: [], tools: [] }} live />,
  );
  expect(screen.queryByText('Recent tools')).toBeNull();
  const progress = {
    plan: [
      { text: 'Read', status: 'completed' as const },
      { text: 'Verify', status: 'in_progress' as const },
    ],
    tools: [
      {
        id: 'cmd',
        name: 'command',
        command: 'npm test',
        status: 'failed' as const,
        durationMs: 120,
        exitCode: 1,
        output: 'missing file',
      },
      { id: 'other', name: 'Read', path: 'app.ts', status: 'running' as const },
      {
        id: 'edit',
        name: 'fileChange',
        path: 'test.ts',
        diff: '-old\n+new',
        status: 'completed' as const,
      },
      {
        id: 'search',
        name: 'webSearch',
        query: 'example',
        status: 'completed' as const,
      },
    ],
  };
  rerender(<TurnProgressRow progress={progress} live />);
  const label = screen.getByText('Plan 1/2');
  const panel = label.closest('details');
  expect(panel?.open).toBe(false);
  fireEvent.click(label);
  expect(panel?.open).toBe(true);
  expect(screen.getByText('120 ms')).toBeTruthy();
  expect(
    screen.getByText('Search for “example”', { selector: 'summary span' }),
  ).toBeTruthy();
  fireEvent.click(screen.getByText('test.ts', { selector: 'summary span' }));
  expect(screen.getByText('+new')).toBeTruthy();
  fireEvent.click(screen.getByText('npm test'));
  expect(screen.getByText(/missing file/).textContent).toContain('Exit code 1');
  rerender(<TurnProgressRow progress={progress} live={false} />);
  expect(screen.queryByText('Running')).toBeNull();
  expect(screen.getAllByText('Unfinished')).toHaveLength(2);
});
