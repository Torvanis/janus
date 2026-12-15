/**
 * Pure helpers for the custom engine model builder: which operations a
 * modality choice makes, starter sections, the placeholders each operation
 * offers, where a placeholder is already placed, caret inserts and the
 * paths of an example answer.
 */

export type JsonValue = null | boolean | number | string | JsonValue[] | { [key: string]: JsonValue };

export interface CallSpec {
  method: string;
  path: string;
}

export interface ResultSpec {
  type: string;
  path?: string;
  /** For scores: where each item's index is, relative to the item. */
  index?: string;
  /** For scores: where each item's score is, relative to the item. */
  score?: string;
}

export interface JobSpec {
  id: string;
  poll: CallSpec;
  status: string;
  done: string[];
  failed?: string[];
  progress?: string;
  error?: string;
  result: ResultSpec;
  fetch?: CallSpec;
  cancel?: CallSpec;
  poll_seconds?: number;
}

/** How a chat engine streams its reply (chat only). */
export interface StreamSpec {
  format: string;
  path?: string;
  body?: Record<string, unknown>;
  delta?: string;
  finish?: string;
  done?: string;
  done_path?: string;
  usage?: Record<string, string>;
  error?: string;
  always?: boolean;
}

export interface ParamSpec {
  required?: boolean;
  unmapped?: string;
  default?: unknown;
  min?: number;
  max?: number;
}

export interface Section {
  request: {
    method: string;
    path: string;
    content_type?: string;
    headers?: Record<string, string>;
    body?: unknown;
    files?: Record<string, { field: string; as?: string }>;
  };
  response: {
    mode?: string;
    result: ResultSpec;
    result_many?: string;
    error?: string;
    job?: JobSpec;
    /** For chat: where the finish reason is. */
    finish?: string;
    /** For chat: the engine's finish values mapped to stop, length or content_filter. */
    finish_map?: Record<string, string>;
  };
  usage?: Record<string, string>;
  params?: Record<string, ParamSpec>;
  constants?: Record<string, unknown>;
  limits: Record<string, number | string | boolean>;
  /** For chat: plain (default) or chatml, how prompt_text writes the conversation. */
  chat_format?: string;
  /** For chat: how the engine streams. */
  stream?: StreamSpec;
}

export interface Template {
  modalities: { in: string[]; out: string[] };
  operations: Record<string, Section>;
  fetch_hosts?: string[];
}

export const IN_MODALITIES = ['text', 'image', 'audio', 'video', 'documents'] as const;
export const OUT_MODALITIES = ['text', 'image', 'video', 'audio', 'embedding', 'score'] as const;
/** Operations the gateway serves today. */
export const SUPPORTED_OPERATIONS = ['chat', 'image', 'image_edit', 'video', 'speech', 'transcribe', 'embed', 'rerank'] as const;
export type Operation = (typeof SUPPORTED_OPERATIONS)[number];

/** Operations that answer in one step: no job mode and no list of several results. */
export const SYNC_ONLY = ['chat', 'speech', 'transcribe', 'embed', 'rerank'];
export const isSyncOnly = (op: string) => SYNC_ONLY.includes(op);

/** Operations a modality choice implies (mirrors customengine.OperationsFor). */
export function operationsFor(inputs: string[], outputs: string[]): { supported: Operation[]; comingSoon: string[] } {
  const has = (list: string[], v: string) => list.includes(v);
  const text = has(inputs, 'text');
  const supported: Operation[] = [];
  // Every kind of work is served today; the list stays for work added later.
  const comingSoon: string[] = [];
  if (text && has(outputs, 'text')) supported.push('chat');
  if (text && has(outputs, 'image')) {
    supported.push('image');
    if (has(inputs, 'image')) supported.push('image_edit');
  }
  if (has(outputs, 'video') && (text || has(inputs, 'image'))) supported.push('video');
  if (text && has(outputs, 'audio')) supported.push('speech');
  if (has(inputs, 'audio') && has(outputs, 'text')) supported.push('transcribe');
  if (text && has(outputs, 'embedding')) supported.push('embed');
  if (has(inputs, 'documents') && has(outputs, 'score')) supported.push('rerank');
  return { supported, comingSoon };
}

/** The result types an operation accepts, the first being the starter's. */
export function resultTypesFor(op: string): string[] {
  if (op === 'transcribe' || op === 'chat') return ['text'];
  if (op === 'embed') return ['vectors'];
  if (op === 'rerank') return ['scores'];
  return ['raw', 'base64', 'url', 'data_url'];
}

/** What each operation's usage counts, for billing. */
export function usageUnitsFor(op: string): string[] {
  if (op === 'chat') return ['prompt_tokens', 'completion_tokens'];
  if (op === 'speech') return ['characters'];
  if (op === 'transcribe') return ['seconds'];
  if (op === 'embed' || op === 'rerank') return ['tokens'];
  return ['seconds', 'images'];
}

/** The placeholder a starter body leads with (named in the body hint). */
export function mainPlaceholder(op: string): string {
  if (op === 'speech' || op === 'embed') return 'input';
  if (op === 'transcribe') return 'file';
  if (op === 'rerank') return 'query';
  if (op === 'chat') return 'prompt_text';
  return 'prompt';
}

/**
 * A path picked from an example answer, made relative to one list item:
 * "$.ranking[0].doc" becomes "$.doc" (index and score paths are read on each item).
 */
export function itemRelative(path: string): string {
  const m = /\[\d+\]((?:(?!\[\d+\]).)*)$/.exec(path);
  return m ? `$${m[1]}` : path;
}

export interface Placeholder {
  name: string;
  required: boolean;
  /** One of the placeholders marked this way is required (chat: messages or prompt_text). */
  oneOf?: boolean;
}

/** Chat placeholders; images only when the model takes images. */
const CHAT_PARAMS = [
  'messages',
  'prompt_text',
  'system',
  'max_tokens',
  'temperature',
  'top_p',
  'stop',
  'seed',
  'images',
  'model',
];
export const CHAT_ONE_OF = ['messages', 'prompt_text'];

const IMAGE_PARAMS = ['prompt', 'negative_prompt', 'width', 'height', 'size', 'n', 'seed', 'steps', 'guidance', 'model'];
const VIDEO_PARAMS = [
  'prompt',
  'negative_prompt',
  'width',
  'height',
  'size',
  'frames',
  'fps',
  'seconds',
  'seed',
  'steps',
  'guidance',
  'model',
  'image',
];

const DATA_PARAMS: Record<string, { names: string[]; required: string[] }> = {
  speech: { names: ['input', 'voice', 'format', 'speed', 'instructions', 'model'], required: ['input'] },
  transcribe: {
    names: ['file', 'filename', 'file_content_type', 'language', 'prompt', 'temperature', 'model'],
    required: ['file'],
  },
  embed: { names: ['input', 'dimensions', 'model'], required: ['input'] },
  rerank: { names: ['query', 'documents', 'top_n', 'model'], required: ['query', 'documents'] },
};

/** Parameters whose values are text, never turned into numbers. */
export const TEXT_PARAMS = [
  'prompt',
  'negative_prompt',
  'input',
  'query',
  'voice',
  'format',
  'instructions',
  'language',
  'system',
  'prompt_text',
  'filename',
  'file_content_type',
  'model',
];

/**
 * The standard parameters an operation can place, required ones marked.
 * inputs (what goes in) decides whether chat offers images.
 */
export function placeholdersFor(op: string, inputs: string[] = []): Placeholder[] {
  if (op === 'chat') {
    return CHAT_PARAMS.filter((name) => name !== 'images' || inputs.includes('image')).map((name) => ({
      name,
      required: false,
      ...(CHAT_ONE_OF.includes(name) ? { oneOf: true } : {}),
    }));
  }
  const data = DATA_PARAMS[op];
  if (data) return data.names.map((name) => ({ name, required: data.required.includes(name) }));
  let names: string[] = [];
  if (op === 'image' || op === 'image_edit') names = [...IMAGE_PARAMS, 'image', 'mask'];
  else if (op === 'video') names = VIDEO_PARAMS;
  return names.map((name) => ({ name, required: name === 'prompt' || (op === 'image_edit' && name === 'image') }));
}

export const TRANSFORMS = ['', 'number', 'string', 'list', 'base64', 'data_url'] as const;

/** A fresh section: POST to "/" with the required inputs placed, the answer in its usual form. */
export function starterSection(op: string): Section {
  const section: Section = {
    request: { method: 'POST', path: '/', content_type: 'json', body: { prompt: '{{prompt}}' } },
    response: { mode: 'sync', result: { type: 'raw' } },
    limits: {},
  };
  if (op === 'image_edit') section.request.files = { image: { field: 'image', as: 'base64' } };
  if (op === 'speech') section.request.body = { input: '{{input}}' };
  if (op === 'transcribe') {
    section.request.content_type = 'multipart';
    delete section.request.body;
    section.request.files = { file: { field: 'file', as: 'part' } };
    section.response.result = { type: 'text', path: '$.text' };
  }
  if (op === 'embed') {
    section.request.body = { input: '{{input}}' };
    section.response.result = { type: 'vectors', path: '$.embeddings' };
  }
  if (op === 'rerank') {
    section.request.body = { query: '{{query}}', documents: '{{documents}}' };
    section.response.result = { type: 'scores', path: '$.scores' };
  }
  if (op === 'chat') {
    section.request.body = { prompt: '{{prompt_text}}', max_tokens: '{{max_tokens}}' };
    section.response.result = { type: 'text', path: '$.text' };
  }
  return section;
}

const tokenRe = (name: string) => new RegExp(`\\{\\{\\s*${name}\\s*(\\||\\}\\})`);

/** True when the section's path, body, headers or files use the placeholder. */
export function isPlaced(section: Section | undefined, name: string): boolean {
  if (!section) return false;
  if (section.request.files && name in section.request.files) return true;
  const text = [
    section.request.path,
    JSON.stringify(section.request.body ?? null),
    JSON.stringify(section.request.headers ?? {}),
  ].join('\n');
  return tokenRe(name).test(text);
}

/** True when the section holds more than a starter (asked before removing it). */
export function hasContent(section: Section | undefined, op: string): boolean {
  if (!section) return false;
  return JSON.stringify(section) !== JSON.stringify(starterSection(op));
}

/** The text a palette chip inserts. */
export function placeholderText(name: string, transform: string, quoted: boolean): string {
  const inner = `{{${name}${transform ? `|${transform}` : ''}}}`;
  return quoted ? `"${inner}"` : inner;
}

/**
 * Inserts at the caret. In a JSON body the placeholder goes in quotes unless
 * the caret already sits between two quotes.
 */
export function insertAt(
  value: string,
  start: number,
  end: number,
  name: string,
  transform: string,
  json: boolean,
): { value: string; caret: number } {
  const before = value.slice(0, start);
  const after = value.slice(end);
  const insideQuotes = before.endsWith('"') && after.startsWith('"');
  const text = placeholderText(name, transform, json && !insideQuotes);
  return { value: before + text + after, caret: start + text.length };
}

/** The JSON-parse error of a text, with its line number when known. */
export function jsonError(text: string): string {
  if (!text.trim()) return '';
  try {
    JSON.parse(text);
    return '';
  } catch (error) {
    const message = (error as Error).message;
    const pos = /position (\d+)/.exec(message);
    if (pos) {
      const line = text.slice(0, Number(pos[1])).split('\n').length;
      return `${message} (line ${line})`;
    }
    return message;
  }
}

const identifier = /^[A-Za-z_][A-Za-z0-9_]*$/;

/** Appends one key or index to a path in the gateway's path syntax. */
export function childPath(parent: string, key: string | number): string {
  if (typeof key === 'number') return `${parent}[${key}]`;
  return identifier.test(key) ? `${parent}.${key}` : `${parent}[${JSON.stringify(key)}]`;
}

/** Sets a dotted key (like "response.job.id") in a section, dropping empty values. */
export function setIn<T extends object>(obj: T, path: string, value: unknown): T {
  const keys = path.split('.');
  const copy: any = structuredClone(obj);
  let node = copy;
  for (const key of keys.slice(0, -1)) {
    if (node[key] == null || typeof node[key] !== 'object') node[key] = {};
    node = node[key];
  }
  const last = keys[keys.length - 1] ?? '';
  if (value === '' || value === undefined) delete node[last];
  else node[last] = value;
  return copy;
}

/** Reads a dotted key from a section. */
export function getIn(obj: unknown, path: string): unknown {
  let node: any = obj;
  for (const key of path.split('.')) {
    if (node == null) return undefined;
    node = node[key];
  }
  return node;
}

/** Problems as the server reports them. */
export interface Problem {
  where: string;
  message: string;
}

export const SECTION_PARTS = ['request', 'response', 'usage', 'params', 'limits', 'stream'] as const;

/**
 * Sorts problems by where they show: a part of an operation's section, the
 * section itself, or the top of the editor.
 */
export function placeProblems(problems: Problem[]): { top: Problem[]; byOp: Record<string, Record<string, Problem[]>> } {
  const top: Problem[] = [];
  const byOp: Record<string, Record<string, Problem[]>> = {};
  for (const p of problems) {
    const text = p.where || p.message;
    const m = /^operations\.([a-z_]+)(?:\.([a-z_]+))?/.exec(text);
    if (!m) {
      top.push(p);
      continue;
    }
    const op = m[1] ?? '';
    const part = m[2] && (SECTION_PARTS as readonly string[]).includes(m[2]) ? m[2] : 'section';
    const parts = (byOp[op] ??= {});
    (parts[part] ??= []).push(p);
  }
  return { top, byOp };
}
