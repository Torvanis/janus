/**
 * Chat tools in the thread and the composer:
 *
 * - SearchActivity: "Searching the web for …" while the provider searches,
 *   then a quiet "Searched the web · 3 searches" line (expandable).
 * - SourcesList: the pages the reply cited, as small cards with the site.
 * - ToolsMenu: the composer's "Tools" control — which tools this chat's
 *   model has (on by default) with a switch each; turned-off tools are
 *   remembered per chat (tools_off on the conversation).
 */
import { useState, type ReactNode } from 'react';
import type { ChatActivity, ChatSource } from './ChatPage';

const ACTIVITY_LABEL: Record<string, { doing: string; did: string }> = {
  web_search: { doing: 'Searching the web', did: 'Searched the web' },
  x_search: { doing: 'Searching X', did: 'Searched X' },
  create_image: { doing: 'Making an image', did: 'Made an image' },
  edit_image: { doing: 'Editing an image', did: 'Edited an image' },
  create_file: { doing: 'Writing a file', did: 'Made a file' },
  read_file: { doing: 'Reading a file', did: 'Read a file' },
  create_video: { doing: 'Making the video', did: 'Made a video' },
  create_music: { doing: 'Making the music', did: 'Made music' },
  remember: { doing: 'Saving to memory', did: 'Saved to memory' },
  ask_user: { doing: 'Asking you', did: 'Asked you' },
  search_chats: { doing: 'Searching your past chats', did: 'Searched your past chats' },
  read_chat: { doing: 'Reading an earlier chat', did: 'Read an earlier chat' },
  read_chat_file: { doing: 'Opening a file from an earlier chat', did: 'Opened a file from an earlier chat' },
  forget: { doing: 'Forgetting', did: 'Updated memory' },
  web_fetch: { doing: 'Reading the page', did: 'Read a page' },
  code_execution: { doing: 'Running code', did: 'Ran code' },
  transcribe: { doing: 'Transcribing', did: 'Transcribed' },
  watch: { doing: 'Watching the video', did: 'Watched the video' },
  // A page, search results or file text kept from the model: it carried
  // instructions aimed at the assistant or was not suitable here.
  withheld: { doing: 'Withholding', did: 'Withheld something it read' },
};

const KIND: Record<string, string> = {
  x_search: 'X',
  create_image: 'Image',
  edit_image: 'Image',
  web_fetch: 'Page',
  code_execution: 'Code',
  create_file: 'File',
  read_file: 'File',
  create_video: 'Video',
  create_music: 'Music',
  remember: 'Memory',
  forget: 'Memory',
  search_chats: 'Chats',
  read_chat: 'Chat',
  read_chat_file: 'File',
  transcribe: 'Sound',
  watch: 'Video',
  withheld: 'Withheld',
};

/** What a tool that did not do its job says (calm, never an alarm). */
const FAILED: Record<string, string> = {
  web_search: 'Couldn’t search the web',
  create_image: 'Couldn’t make the picture',
  edit_image: 'Couldn’t edit the picture',
  create_file: 'Couldn’t make the file',
  read_file: 'Couldn’t read the file',
  create_video: 'Couldn’t make the video',
  create_music: 'Couldn’t make the music',
  remember: 'Couldn’t save to memory',
  forget: 'Couldn’t update memory',
  search_chats: 'Couldn’t search your past chats',
  read_chat: 'Couldn’t read the earlier chat',
  read_chat_file: 'Couldn’t open the file',
  web_fetch: 'Couldn’t read the page',
  transcribe: 'Couldn’t transcribe it',
  watch: 'Couldn’t watch the video',
};

/** Who searched the web: "with Grok", "with Janus". */
function searchedWith(calls: ChatActivity[]): string {
  const by = [...new Set(calls.map((a) => a.by).filter((b): b is string => !!b))];
  return by.length > 0 ? ` with ${by.join(' and ')}` : '';
}

/** A provider refused to search, so Janus did: said in the summary. */
function searchedInstead(activity: ChatActivity[]): string {
  const who = activity.find((a) => a.instead_of)?.instead_of;
  return who ? `, because ${who} would not search for this model` : '';
}

function finished(a: ChatActivity): boolean {
  return a.status !== 'searching';
}

/** The summary of one tool's calls: how it went, in words. */
function outcome(type: string, calls: ChatActivity[]): { text: string; failed: number } {
  const failed = calls.filter((a) => a.status === 'failed').length;
  const stopped = calls.filter((a) => a.status === 'stopped').length;
  if (failed + stopped < calls.length)
    return {
      text:
        label(type, true) +
        searchedWith(calls.filter((a) => a.status !== 'failed' && a.status !== 'stopped')) +
        searchedInstead(calls),
      failed,
    };
  if (failed === 0) {
    const doing = label(type, false);
    return { text: `Stopped ${doing.charAt(0).toLowerCase()}${doing.slice(1)}`, failed: 0 };
  }
  return { text: (FAILED[type] ?? 'Couldn’t finish') + searchedWith(calls), failed: calls.length > 1 ? failed : 0 };
}

/** Long-running tools: say how long they take while they run. */
const WAIT: Record<string, string> = {
  create_image: ' — this can take up to a minute',
  edit_image: ' — this can take up to a minute',
  create_video: ' — videos take one to a few minutes',
  create_music: ' — about half a minute',
};

/** Tools whose live line names the file or chat instead of "for “…”". */
const SHOWS_NAME = new Set(['create_file', 'read_file', 'read_chat', 'read_chat_file']);

function label(type: string, done: boolean): string {
  const l = ACTIVITY_LABEL[type];
  if (l) return done ? l.did : l.doing;
  return done ? 'Searched' : 'Searching';
}

export function SearchActivity({ activity, streaming }: { activity?: ChatActivity[]; streaming: boolean }): ReactNode {
  if (!activity || activity.length === 0) return null;
  const running = streaming ? activity.find((a) => a.status === 'searching') : undefined;
  const last = [...activity].reverse().find((a) => a.query);
  if (running || (streaming && activity.every(finished) && !last)) {
    const a = running ?? activity[activity.length - 1]!;
    return (
      <div className="chat-activity chat-activity-live" role="status" aria-live="polite">
        <span className="chat-activity-spinner" aria-hidden="true" />
        <span>
          {label(a.type, false)}
          {searchedWith([a])}
          {last?.query && !WAIT[a.type] && !SHOWS_NAME.has(a.type) ? (
            <span className="chat-activity-query"> for “{last.query}”</span>
          ) : null}
          {SHOWS_NAME.has(a.type) && a.query ? <span className="chat-activity-query"> {a.query}</span> : null}
          {WAIT[a.type] ? <span className="chat-activity-query">{WAIT[a.type]}</span> : null}…
        </span>
      </div>
    );
  }
  const searches = activity.filter((a) => a.type === 'web_search' || a.type === 'x_search');
  const runs = activity.filter((a) => a.type === 'code_execution' && (a.code || a.output));
  const images = activity.filter((a) => a.type === 'create_image' || a.type === 'edit_image').length;
  const types = [...new Set(activity.map((a) => a.type))];
  const outcomes = types.map((t) =>
    outcome(
      t,
      activity.filter((a) => a.type === t),
    ),
  );
  const summary = outcomes.map((o) => o.text).join(' and ');
  const didntWork = outcomes.reduce((n, o) => n + o.failed, 0);
  const allFailed = activity.every((a) => a.status === 'failed' || a.status === 'stopped');
  const queries = activity.filter((a) => (a.query || a.error) && a.type !== 'code_execution');
  return (
    <details
      className="chat-activity"
      data-outcome={allFailed ? 'failed' : undefined}
      data-kind={
        types.every((t) => t === 'code_execution')
          ? 'code'
          : types.every((t) => t === 'create_image' || t === 'edit_image' || t === 'create_video' || t === 'create_music')
            ? 'image'
            : types.every((t) => t === 'create_file' || t === 'read_file' || t === 'remember' || t === 'forget')
              ? 'file'
              : 'search'
      }
    >
      <summary>
        {summary}
        <span className="chat-activity-count">
          {searches.length > 1 ? ` · ${searches.length} searches` : ''}
          {images > 1 ? ` · ${images} images` : ''}
          {didntWork > 0 ? ` · ${didntWork} didn’t work` : ''}
        </span>
      </summary>
      {runs.map((a, i) => (
        <div key={`run-${i}`} className="chat-code-run">
          {a.code ? (
            <pre className="chat-code-run-src" aria-label="Code the model ran">
              <code>{a.code}</code>
            </pre>
          ) : null}
          {a.output ? (
            <pre className="chat-code-run-out" aria-label="Output">
              <code>{a.output}</code>
            </pre>
          ) : null}
        </div>
      ))}
      {queries.length > 0 ? (
        <ul className="chat-activity-list">
          {queries.map((a, i) => (
            <li key={i} data-status={a.status}>
              <span className="chat-activity-kind">{KIND[a.type] ?? 'Web'}</span> {a.query}
              {a.status === 'failed' ? (
                <span className="chat-activity-error"> — didn’t work{a.error ? `: ${a.error}` : ''}</span>
              ) : a.status === 'stopped' ? (
                <span className="chat-activity-error"> — stopped</span>
              ) : null}
            </li>
          ))}
        </ul>
      ) : null}
    </details>
  );
}

/**
 * Google wants its Search Suggestions shown, as it made them, with an answer
 * that rests on its search. They are Google's HTML, so they go into a frame
 * that runs no scripts and is cut off from this page; only its links work, and
 * they open in a new tab.
 */
export function SearchSuggestions({ html }: { html?: string }): ReactNode {
  if (!html) return null;
  return (
    <iframe
      className="chat-search-suggestions"
      title="Google Search Suggestions"
      sandbox="allow-popups allow-popups-to-escape-sandbox"
      referrerPolicy="no-referrer"
      srcDoc={html.replace(/<a\s(?![^>]*\btarget=)/gi, '<a target="_blank" rel="noopener noreferrer" ')}
    />
  );
}

export function SourcesList({ sources }: { sources?: ChatSource[] }): ReactNode {
  const [all, setAll] = useState(false);
  if (!sources || sources.length === 0) return null;
  const shown = all ? sources : sources.slice(0, 4);
  return (
    <div className="chat-sources" aria-label="Sources">
      <div className="chat-sources-title">Sources</div>
      <ol className="chat-sources-list">
        {shown.map((s, i) => (
          <li key={s.url}>
            <a href={s.url} target="_blank" rel="noreferrer noopener" className="chat-source" title={s.url}>
              <span className="chat-source-n">{i + 1}</span>
              <span className="chat-source-text">
                <span className="chat-source-title">{s.title || s.host || s.url}</span>
                {s.title && s.host ? <span className="chat-source-host">{s.host}</span> : null}
              </span>
            </a>
          </li>
        ))}
      </ol>
      {sources.length > 4 ? (
        <button type="button" className="chat-act chat-sources-more" onClick={() => setAll((v) => !v)}>
          {all ? 'Show fewer' : `Show all ${sources.length}`}
        </button>
      ) : null}
    </div>
  );
}

export interface ToolInfo {
  id: string;
  label: string;
  description: string;
}
