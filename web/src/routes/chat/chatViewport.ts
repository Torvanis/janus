/* Chat sizing on small and keyboard-shortened screens. */

/**
 * Keeps a scrolling thread on its newest message when the thread itself gets
 * shorter or taller (the phone keyboard opening, a banner appearing above the
 * composer, the composer growing), not only when its content grows.
 *
 * Shrinking a scroller keeps its scrollTop, so the end of the thread slides
 * under the composer. It is pinned back to the end when the reader was there
 * before the resize (judged against the previous height) or is following the
 * reply.
 */

/** True when the end of the content was within `slack` px of the bottom. */
export function wasAtBottom(scrollHeight: number, scrollTop: number, clientHeight: number, slack: number): boolean {
  return scrollHeight - scrollTop - clientHeight <= slack;
}

export function pinToBottomOnResize(el: HTMLElement, following: () => boolean, slack: number): () => void {
  if (typeof ResizeObserver === 'undefined') return () => undefined;
  let lastHeight = el.clientHeight;
  const ro = new ResizeObserver(() => {
    const height = el.clientHeight;
    if (height === lastHeight) return;
    const atEnd = wasAtBottom(el.scrollHeight, el.scrollTop, lastHeight, slack);
    lastHeight = height;
    if (atEnd || following()) el.scrollTop = el.scrollHeight;
  });
  ro.observe(el);
  return () => ro.disconnect();
}

/**
 * The composer's tallest size: 40% of what is on screen (the visual viewport,
 * which is the room above the phone keyboard while it is up), at least 160px
 * unless that would take more than half of a small screen.
 */
export function composerMaxHeight(win: Window): number {
  const visible = win.visualViewport?.height ?? win.innerHeight;
  return Math.round(Math.max(Math.min(160, visible * 0.5), visible * 0.4));
}
