import { afterEach, expect, it, vi } from 'vitest';
import { copyText } from './clipboard';

const exec = vi.fn();
Object.defineProperty(document, 'execCommand', { value: exec, configurable: true });
afterEach(() => {
  vi.unstubAllGlobals();
  exec.mockReset();
});

it('uses the clipboard API where the browser offers it', async () => {
  const writeText = vi.fn(async () => {});
  vi.stubGlobal('navigator', { clipboard: { writeText } });
  expect(await copyText('secret')).toBe(true);
  expect(writeText).toHaveBeenCalledWith('secret');
  expect(exec).not.toHaveBeenCalled();
});

it('copies a selection on plain http and puts the focus back', async () => {
  vi.stubGlobal('navigator', {});
  const button = document.body.appendChild(document.createElement('button'));
  button.focus();
  let selected = '';
  exec.mockImplementation(() => {
    selected = (document.activeElement as HTMLTextAreaElement).value;
    return true;
  });
  expect(await copyText('secret')).toBe(true);
  expect(selected).toBe('secret');
  expect(document.querySelector('textarea')).toBeNull();
  expect(document.activeElement).toBe(button);
});

it('reports a copy nobody allowed', async () => {
  vi.stubGlobal('navigator', { clipboard: { writeText: () => Promise.reject(new Error('denied')) } });
  exec.mockReturnValue(false);
  expect(await copyText('secret')).toBe(false);
  exec.mockImplementation(() => {
    throw new Error('blocked');
  });
  expect(await copyText('secret')).toBe(false);
  expect(document.querySelector('textarea')).toBeNull();
});
