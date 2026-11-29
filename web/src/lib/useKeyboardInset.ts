import { useEffect } from 'react';

/**
 * The on-screen keyboard, as CSS.
 *
 * Phones do not shrink `100dvh` for the keyboard: iOS Safari lays it over the
 * page, and Android Chrome only resizes the layout with
 * `interactive-widget=resizes-content` (set in index.html). So the visual
 * viewport is the one honest measure of the room left above the keyboard.
 * This keeps three things on `<html>` up to date:
 *
 *  - `--janus-vvh`: the visual viewport height in px (what is on screen);
 *  - `--janus-keyboard-inset`: how much of the layout viewport the keyboard
 *    covers, in px (0 when the layout itself shrank, as on Android);
 *  - `data-keyboard="open"` while a keyboard is up, so the shell can hide the
 *    bottom tab bar and full-height screens can fit above the keyboard.
 *
 * Pinch-zoom also shrinks the visual viewport, so a zoomed viewport
 * (scale > 1.01) is never read as a keyboard: the last values stay.
 */

/** Space a keyboard takes at the least; browser bars change less than this. */
export const KEYBOARD_MIN_PX = 120;
const ZOOM_SCALE = 1.01;

export interface KeyboardState {
  vvh: number;
  inset: number;
  open: boolean;
}

/** True for a focused element that brings up a text keyboard. */
export function isTextField(el: Element | null): boolean {
  if (!el) return false;
  if (el instanceof HTMLTextAreaElement) return !el.readOnly && !el.disabled;
  if (el instanceof HTMLInputElement) {
    const nonText = ['button', 'checkbox', 'color', 'file', 'hidden', 'image', 'radio', 'range', 'reset', 'submit'];
    return !nonText.includes(el.type) && !el.readOnly && !el.disabled;
  }
  return el instanceof HTMLElement && el.isContentEditable === true;
}

/**
 * Reads the keyboard from the window. `baseline` is the tallest layout
 * height seen at this width: when the layout itself shrinks (Android,
 * resizes-content) the inset stays 0 and a focused text field plus a layout
 * shorter than the baseline is what says the keyboard is up.
 */
export function readKeyboard(win: Window, baseline: number): KeyboardState | null {
  const vv = win.visualViewport;
  if (!vv || vv.scale > ZOOM_SCALE) return null;
  const vvh = vv.height;
  const inset = Math.max(0, Math.round(win.innerHeight - vv.height - vv.offsetTop));
  const touch = typeof win.matchMedia === 'function' && win.matchMedia('(pointer: coarse)').matches;
  const typing = touch && isTextField(win.document.activeElement);
  const open = inset > KEYBOARD_MIN_PX || (typing && baseline - vvh > KEYBOARD_MIN_PX);
  return { vvh, inset, open };
}

/**
 * Starts tracking the keyboard on `win` and returns the cleanup. Updates are
 * batched to one per animation frame.
 */
export function installKeyboardInset(win: Window = window): () => void {
  const vv = win.visualViewport;
  if (!vv) return () => undefined;
  const root = win.document.documentElement;
  let width = win.innerWidth;
  let baseline = win.innerHeight;
  let frame = 0;

  const apply = () => {
    frame = 0;
    if (win.innerWidth !== width) {
      // A rotation: the old tallest height means nothing at the new width.
      width = win.innerWidth;
      baseline = win.innerHeight;
    }
    const state = readKeyboard(win, baseline);
    if (!state) return;
    // Only a closed keyboard teaches us the full height (an open one on
    // Android shrinks innerHeight too).
    if (!state.open) baseline = Math.max(baseline, win.innerHeight, state.vvh);
    root.style.setProperty('--janus-vvh', `${Math.round(state.vvh)}px`);
    root.style.setProperty('--janus-keyboard-inset', `${state.inset}px`);
    if (state.open) root.setAttribute('data-keyboard', 'open');
    else root.removeAttribute('data-keyboard');
  };
  const schedule = () => {
    if (frame) return;
    frame = win.requestAnimationFrame(apply);
  };

  apply();
  vv.addEventListener('resize', schedule);
  vv.addEventListener('scroll', schedule);
  win.addEventListener('resize', schedule);
  win.addEventListener('focusin', schedule);
  win.addEventListener('focusout', schedule);
  return () => {
    if (frame) win.cancelAnimationFrame(frame);
    vv.removeEventListener('resize', schedule);
    vv.removeEventListener('scroll', schedule);
    win.removeEventListener('resize', schedule);
    win.removeEventListener('focusin', schedule);
    win.removeEventListener('focusout', schedule);
    root.style.removeProperty('--janus-vvh');
    root.style.removeProperty('--janus-keyboard-inset');
    root.removeAttribute('data-keyboard');
  };
}

/** Installs the keyboard tracking for the app's lifetime (once, in the shell). */
export function useKeyboardInset(): void {
  useEffect(() => installKeyboardInset(window), []);
}
