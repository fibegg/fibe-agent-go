import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, fireEvent } from '@testing-library/react';
import { ModelSelector } from './model-selector';

describe('ModelSelector', () => {
  it('returns null when visible is false', () => {
    const { container } = render(
      <ModelSelector
        currentModel=""
        options={['flash', 'pro']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible={false}
      />,
    );
    expect(container.firstChild).toBeNull();
  });

  it('renders read-only trigger when visible and modelLocked', () => {
    render(
      <ModelSelector
        currentModel="flash"
        options={['flash', 'pro']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
        modelLocked
      />,
    );
    expect(screen.getByLabelText('Model in use')).toBeTruthy();
    expect(screen.getByText('flash')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /select model/i })).toBeNull();
  });

  it('renders trigger with Model (default) when currentModel is empty', () => {
    render(
      <ModelSelector
        currentModel=""
        options={['flash', 'pro']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
      />,
    );
    expect(screen.getByRole('button', { name: 'Select model' })).toBeTruthy();
    expect(screen.getByText('Model (default)')).toBeTruthy();
  });

  it('opens dropdown with options when trigger is clicked', () => {
    render(
      <ModelSelector
        currentModel=""
        options={['flash', 'pro']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    expect(screen.getByRole('listbox', { name: 'Model options' })).toBeTruthy();
    expect(
      screen.getByRole('option', { name: 'Model (default)' }),
    ).toBeTruthy();
    expect(screen.getByRole('option', { name: 'flash' })).toBeTruthy();
    expect(screen.getByRole('option', { name: 'pro' })).toBeTruthy();
  });

  it('can force the dropdown to open below the trigger with scrollable height', () => {
    Object.defineProperty(window, 'innerHeight', {
      value: 500,
      configurable: true,
    });
    const options = Array.from({ length: 30 }, (_, index) => `model-${index}`);
    render(
      <ModelSelector
        currentModel=""
        options={options}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
        variant="settings"
        dropdownPlacement="bottom"
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));

    const listbox = screen.getByRole('listbox', { name: 'Model options' });
    expect(listbox).toBeTruthy();
    expect(listbox.style.position).toBe('fixed');
    expect(listbox.style.top).toBeTruthy();
    expect(listbox.style.bottom).toBe('');
    expect(Number.parseFloat(listbox.style.maxHeight)).toBeLessThanOrEqual(384);
    expect(listbox.querySelector('.overflow-auto')).toBeTruthy();
  });

  it('calls onSelect with option when clicking unselected option', () => {
    const onSelect = vi.fn();
    render(
      <ModelSelector
        currentModel=""
        options={['flash', 'pro']}
        onSelect={onSelect}
        onInputChange={vi.fn()}
        visible
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    fireEvent.click(screen.getByRole('option', { name: 'pro' }));
    expect(onSelect).toHaveBeenCalledWith('pro');
  });

  it('calls onSelect with empty string when clicking Model (default)', () => {
    const onSelect = vi.fn();
    render(
      <ModelSelector
        currentModel="pro"
        options={['flash', 'pro']}
        onSelect={onSelect}
        onInputChange={vi.fn()}
        visible
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    fireEvent.click(screen.getByRole('option', { name: 'Model (default)' }));
    expect(onSelect).toHaveBeenCalledWith('');
  });

  it('selects a literal model name matching the translated reset option', () => {
    const onSelect = vi.fn();
    render(
      <ModelSelector
        currentModel="other"
        options={['other', 'Model (default)']}
        onSelect={onSelect}
        onInputChange={vi.fn()}
        visible
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    const [, literal] = screen.getAllByRole('option', { name: 'Model (default)' });
    fireEvent.click(literal);
    expect(onSelect).toHaveBeenCalledWith('Model (default)');
  });

  it('shows Custom model option and calls onInputChange when entering custom value', () => {
    const onInputChange = vi.fn();
    const onSelect = vi.fn();
    render(
      <ModelSelector
        currentModel=""
        options={[]}
        onSelect={onSelect}
        onInputChange={onInputChange}
        visible
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    fireEvent.click(screen.getByRole('option', { name: 'Custom model…' }));
    const input = screen.getByLabelText('Custom model name');
    expect(input).toBeTruthy();
    fireEvent.change(input, { target: { value: 'custom' } });
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(onInputChange).toHaveBeenCalledWith('custom');
    expect(onSelect).toHaveBeenCalledWith('custom');
  });

  it('renders refresh button when onRefresh is provided', () => {
    render(
      <ModelSelector
        currentModel=""
        options={['a']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
        onRefresh={vi.fn()}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    expect(screen.getByRole('button', { name: 'Refresh models' })).toBeTruthy();
  });

  it('does not render refresh button when onRefresh is undefined', () => {
    render(
      <ModelSelector
        currentModel=""
        options={['a']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    expect(screen.queryByRole('button', { name: 'Refresh models' })).toBeNull();
  });

  it('calls onRefresh when refresh button is clicked', () => {
    const onRefresh = vi.fn();
    render(
      <ModelSelector
        currentModel=""
        options={['a']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
        onRefresh={onRefresh}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    fireEvent.click(screen.getByRole('button', { name: 'Refresh models' }));
    expect(onRefresh).toHaveBeenCalledOnce();
  });

  it('disables refresh button when refreshing is true', () => {
    render(
      <ModelSelector
        currentModel=""
        options={['a']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
        onRefresh={vi.fn()}
        refreshing
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    const btn = screen.getByRole('button', { name: 'Refresh models' });
    expect(btn.hasAttribute('disabled')).toBe(true);
  });

  it('renders search input and filters options', () => {
    render(
      <ModelSelector
        currentModel=""
        options={['flash', 'pro', 'ultra']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    const searchInput = screen.getByLabelText('Search models');
    expect(searchInput).toBeTruthy();
    fireEvent.change(searchInput, { target: { value: 'pro' } });
    expect(screen.getByRole('option', { name: 'pro' })).toBeTruthy();
    expect(screen.queryByRole('option', { name: 'flash' })).toBeNull();
    expect(screen.queryByRole('option', { name: 'ultra' })).toBeNull();
  });

  it('shows no-match message when search has no results', () => {
    render(
      <ModelSelector
        currentModel=""
        options={['flash', 'pro']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
    fireEvent.change(screen.getByLabelText('Search models'), {
      target: { value: 'xyz' },
    });
    expect(screen.getByText(/No models match/)).toBeTruthy();
  });

  it('trigger button is present in the DOM regardless of viewport width', () => {
    render(
      <ModelSelector
        currentModel=""
        options={['flash']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
      />,
    );
    const btn = screen.getByRole('button', { name: 'Select model' });
    expect(btn).toBeTruthy();
    // Must NOT have the old "hidden md:flex" class that hid it on mobile
    expect(btn.className).not.toContain('hidden md:');
  });

  it('trigger container does not have hidden md:block class', () => {
    const { container } = render(
      <ModelSelector
        currentModel=""
        options={['flash']}
        onSelect={vi.fn()}
        onInputChange={vi.fn()}
        visible
      />,
    );
    // The wrapper div must NOT hide below md breakpoint
    const wrapper = container.firstElementChild as HTMLElement;
    expect(wrapper?.className ?? '').not.toContain('hidden md:block');
  });

  describe('touchstart closes dropdown', () => {
    beforeEach(() => {
      // Provide a minimal visualViewport stub so effect runs without error
      Object.defineProperty(window, 'visualViewport', {
        value: {
          height: 800,
          addEventListener: vi.fn(),
          removeEventListener: vi.fn(),
        },
        configurable: true,
      });
    });

    afterEach(() => {
      Object.defineProperty(window, 'visualViewport', {
        value: undefined,
        configurable: true,
      });
    });

    it('closes dropdown on touchstart outside the component', () => {
      render(
        <ModelSelector
          currentModel=""
          options={['flash']}
          onSelect={vi.fn()}
          onInputChange={vi.fn()}
          visible
        />,
      );
      fireEvent.click(screen.getByRole('button', { name: 'Select model' }));
      // Dropdown is open (panelRect is set asynchronously via getBoundingClientRect;
      // in JSDOM it returns all zeros so the panel may not render via portal, but
      // the touchstart listener should still fire and close state)
      fireEvent.touchStart(document.body);
      // After outside touchstart the button should reflect closed state
      const btn = screen.getByRole('button', { name: 'Select model' });
      expect(btn.getAttribute('aria-expanded')).toBe('false');
    });
  });

  describe('inline flat picker variant', () => {
    it('renders searchable options directly inline without a nested trigger dropdown', () => {
      const onSelect = vi.fn();
      const onRefresh = vi.fn();
      render(
        <ModelSelector
          currentModel="pro"
          options={['flash', 'pro', 'ultra']}
          onSelect={onSelect}
          onInputChange={vi.fn()}
          onRefresh={onRefresh}
          visible
          variant="inline"
        />,
      );

      expect(screen.queryByRole('button', { name: 'Select model' })).toBeNull();
      expect(screen.getByRole('listbox', { name: 'Model options' })).toBeTruthy();
      expect(screen.getByRole('option', { name: 'flash' })).toBeTruthy();
      expect(
        screen.getByRole('option', { name: 'pro' }).getAttribute('aria-selected'),
      ).toBe('true');

      fireEvent.change(screen.getByLabelText('Search models'), {
        target: { value: 'ult' },
      });
      expect(screen.getByRole('option', { name: 'ultra' })).toBeTruthy();
      expect(screen.queryByRole('option', { name: 'flash' })).toBeNull();

      fireEvent.click(screen.getByRole('option', { name: 'ultra' }));
      expect(onSelect).toHaveBeenCalledWith('ultra');

      fireEvent.click(screen.getByRole('button', { name: 'Refresh models' }));
      expect(onRefresh).toHaveBeenCalledOnce();
    });
  });
});
