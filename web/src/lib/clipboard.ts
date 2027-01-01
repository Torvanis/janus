/**
 * Copy text and say whether it worked, so nobody is told "Copied" about a value
 * that is not on the clipboard. Browsers offer the clipboard API only on https
 * and localhost, and a person can deny it; a gateway opened over plain http
 * falls back to copying a selection.
 */
export async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    const focused = document.activeElement;
    const area = document.createElement('textarea');
    area.value = text;
    area.setAttribute('readonly', '');
    area.style.position = 'fixed';
    area.style.opacity = '0';
    document.body.appendChild(area);
    try {
      area.focus({ preventScroll: true });
      area.select();
      return document.execCommand('copy');
    } catch {
      return false;
    } finally {
      area.remove();
      if (focused instanceof HTMLElement) focused.focus({ preventScroll: true });
    }
  }
}
