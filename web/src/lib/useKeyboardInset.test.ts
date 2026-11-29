import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, renderHook } from '@testing-library/react';
import { installKeyboardInset, isTextField, useKeyboardInset } from './useKeyboardInset';

/** A visual viewport the test drives (jsdom has none). */
class FakeViewport extends EventTarget {
  height = 844;
  width = 390;
  offsetTop = 0;
  offsetLeft = 0;
  scale = 1;
}

let vv: FakeViewport;
let frames: FrameRequestCallback[];
let coarse: boolean;
const root = document.documentElement;

function setInnerHeight(h: number) {
  Object.defineProperty(window, 'innerHeight', { configurable: true, value: h });
}
/** Runs the queued animation frames (updates are batched to one per frame). */
function flush() {
  const run = frames;
  frames = [];
  run.forEach((f) => f(0));
}
function keyboard(height: number, opts: { scale?: number; offsetTop?: number } = {}) {
  vv.height = height;
  vv.scale = opts.scale ?? 1;
  vv.offsetTop = opts.offsetTop ?? 0;
  vv.dispatchEvent(new Event('resize'));
  flush();
}

beforeEach(() => {
  vv = new FakeViewport();
  frames = [];
  coarse = true;
  Object.defineProperty(window, 'visualViewport', { configurable: true, value: vv });
  Object.defineProperty(window, 'innerWidth', { configurable: true, value: 390 });
  setInnerHeight(844);
  vi.stubGlobal('requestAnimationFrame', (f: FrameRequestCallback) => frames.push(f));
  vi.stubGlobal('cancelAnimationFrame', () => {
    frames = [];
  });
  vi.stubGlobal('matchMedia', (q: string) => ({ matches: q === '(pointer: coarse)' ? coarse : false }) as MediaQueryList);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  document.body.innerHTML = '';
  root.removeAttribute('data-keyboard');
  root.style.removeProperty('--janus-vvh');
  root.style.removeProperty('--janus-keyboard-inset');
});

describe('installKeyboardInset', () => {
  it('publishes the visible height with no keyboard', () => {
    const stop = installKeyboardInset(window);
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('844px');
    expect(root.style.getPropertyValue('--janus-keyboard-inset')).toBe('0px');
    expect(root.hasAttribute('data-keyboard')).toBe(false);
    stop();
  });

  it('marks a keyboard laid over the page (iOS) open, and closed again', () => {
    const stop = installKeyboardInset(window);
    keyboard(508);
    expect(root.getAttribute('data-keyboard')).toBe('open');
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('508px');
    expect(root.style.getPropertyValue('--janus-keyboard-inset')).toBe('336px');

    keyboard(844);
    expect(root.hasAttribute('data-keyboard')).toBe(false);
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('844px');
    expect(root.style.getPropertyValue('--janus-keyboard-inset')).toBe('0px');
    stop();
  });

  it('counts a panned visual viewport out of the inset', () => {
    const stop = installKeyboardInset(window);
    keyboard(508, { offsetTop: 100 });
    expect(root.style.getPropertyValue('--janus-keyboard-inset')).toBe('236px');
    expect(root.getAttribute('data-keyboard')).toBe('open');
    stop();
  });

  it('ignores a browser bar sized change', () => {
    const stop = installKeyboardInset(window);
    keyboard(844 - 60);
    expect(root.hasAttribute('data-keyboard')).toBe(false);
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('784px');
    stop();
  });

  it('never reads pinch-zoom as a keyboard', () => {
    const stop = installKeyboardInset(window);
    keyboard(422, { scale: 2 });
    expect(root.hasAttribute('data-keyboard')).toBe(false);
    // The last unzoomed values stay.
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('844px');
    expect(root.style.getPropertyValue('--janus-keyboard-inset')).toBe('0px');
    stop();
  });

  describe('a layout that shrinks with the keyboard (Android resizes-content)', () => {
    function typeAndResize(focus: boolean) {
      const ta = document.createElement('textarea');
      document.body.appendChild(ta);
      if (focus) ta.focus();
      window.dispatchEvent(new FocusEvent('focusin'));
      flush();
      setInnerHeight(508);
      keyboard(508);
    }

    it('is open while a text field has focus on a touch screen', () => {
      const stop = installKeyboardInset(window);
      typeAndResize(true);
      expect(root.style.getPropertyValue('--janus-keyboard-inset')).toBe('0px');
      expect(root.getAttribute('data-keyboard')).toBe('open');

      (document.activeElement as HTMLElement).blur();
      setInnerHeight(844);
      keyboard(844);
      expect(root.hasAttribute('data-keyboard')).toBe(false);
      stop();
    });

    it('is not open for a plain window resize without a focused text field', () => {
      const stop = installKeyboardInset(window);
      typeAndResize(false);
      expect(root.hasAttribute('data-keyboard')).toBe(false);
      stop();
    });

    it('is not open with a mouse (a desktop window made shorter)', () => {
      coarse = false;
      const stop = installKeyboardInset(window);
      typeAndResize(true);
      expect(root.hasAttribute('data-keyboard')).toBe(false);
      stop();
    });
  });

  it('batches a burst of events into one update per frame', () => {
    const stop = installKeyboardInset(window);
    vv.height = 500;
    for (let i = 0; i < 5; i++) vv.dispatchEvent(new Event('resize'));
    vv.dispatchEvent(new Event('scroll'));
    expect(frames).toHaveLength(1);
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('844px');
    flush();
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('500px');
    stop();
  });

  it('cleans up: listeners, pending frame, variables and the attribute', () => {
    const stop = installKeyboardInset(window);
    keyboard(508);
    expect(root.getAttribute('data-keyboard')).toBe('open');
    vv.dispatchEvent(new Event('resize'));
    stop();
    expect(frames).toHaveLength(0);
    expect(root.hasAttribute('data-keyboard')).toBe(false);
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('');
    expect(root.style.getPropertyValue('--janus-keyboard-inset')).toBe('');
    keyboard(400);
    expect(frames).toHaveLength(0);
    expect(root.hasAttribute('data-keyboard')).toBe(false);
  });

  it('does nothing without a visual viewport', () => {
    Object.defineProperty(window, 'visualViewport', { configurable: true, value: null });
    const stop = installKeyboardInset(window);
    expect(root.style.getPropertyValue('--janus-vvh')).toBe('');
    stop();
  });
});

it('useKeyboardInset installs once and cleans up on unmount', () => {
  const { unmount } = renderHook(() => useKeyboardInset());
  keyboard(508);
  expect(root.getAttribute('data-keyboard')).toBe('open');
  unmount();
  expect(root.hasAttribute('data-keyboard')).toBe(false);
  expect(root.style.getPropertyValue('--janus-vvh')).toBe('');
});

it('knows which fields bring up a text keyboard', () => {
  const input = (type: string) => Object.assign(document.createElement('input'), { type });
  expect(isTextField(document.createElement('textarea'))).toBe(true);
  expect(isTextField(input('text'))).toBe(true);
  expect(isTextField(input('search'))).toBe(true);
  expect(isTextField(input('checkbox'))).toBe(false);
  expect(isTextField(input('button'))).toBe(false);
  expect(isTextField(Object.assign(document.createElement('textarea'), { readOnly: true }))).toBe(false);
  expect(isTextField(document.createElement('button'))).toBe(false);
  expect(isTextField(null)).toBe(false);
});
