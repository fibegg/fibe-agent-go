import { describe, expect, it } from 'vitest';
import { computeFloatingPanelRect } from './chat-header-utils';

describe('model picker placement', () => {
  it('fits above the composer and inside the right viewport edge', () => {
    const trigger = document.createElement('button');
    trigger.getBoundingClientRect = () =>
      new DOMRect(window.innerWidth - 80, 310, 64, 44);
    const panel = computeFloatingPanelRect(trigger, 360, 'above');
    expect(panel.top).toBe(302);
    expect(panel.maxHeight).toBe(294);
    expect(panel.left + panel.width).toBeLessThanOrEqual(window.innerWidth - 8);
  });
});
