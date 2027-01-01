import { useEffect, useState, type ReactNode } from 'react';
import { Badge, Field } from '../../components/ui';
import { SaveBar, ToggleRow, type ChatTabProps, type ChatWebPages, type WebPagePolicy } from './ChatAdmin';
import { useEdits, useReportDirty, useSaveChat, type ChatAdminPatch } from './chatEdits';

const TRUST: Record<WebPagePolicy['tls_trust'], string> = {
  system: 'System roots',
  custom: 'System roots + Settings → Certificates',
  'custom-only': 'Only Settings → Certificates (sites signed by your CAs)',
};

const EMPTY: ChatWebPages = {
  allow_private: false,
  allow_networks: [],
  deny_networks: [],
  allow_domains: [],
  deny_domains: [],
  ports: [],
  https_only: false,
  tls_trust: '',
};

/** "10.0.0.0/8, 192.168.1.0/24" or one per line → a list. */
export function splitEntries(v: string): string[] {
  return v
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);
}

/** The note on a field a JANUS_WEB_* variable set when Janus started. */
function lockNote(env: string | undefined): string | undefined {
  return env ? `Set by ${env} when Janus started; change or remove the variable to edit it here.` : undefined;
}

/** One list of networks or sites, typed one per line or separated by commas. */
function ListField({
  label,
  hint,
  value,
  locked,
  shown,
  placeholder,
  onChange,
}: {
  label: string;
  hint: string;
  value: string[];
  locked?: string;
  /** What applies when locked (the variable's value). */
  shown: string[];
  placeholder: string;
  onChange: (v: string[]) => void;
}): ReactNode {
  const [text, setText] = useState(value.join('\n'));
  // Follow a reset or a save; leave the text being typed alone.
  useEffect(() => {
    setText((t) => (splitEntries(t).join(',') === value.join(',') ? t : value.join('\n')));
  }, [value]);
  return (
    <Field label={label} hint={lockNote(locked) ?? hint}>
      <textarea
        className="textarea mono"
        aria-label={label}
        rows={3}
        disabled={!!locked}
        value={locked ? shown.join('\n') : text}
        placeholder={placeholder}
        onChange={(e) => {
          setText(e.target.value);
          onChange(splitEntries(e.target.value));
        }}
      />
    </Field>
  );
}

/**
 * Administration → Chat → Web pages: which pages models may make Janus
 * read (read_page, deep research). Saved rules apply on every replica
 * within seconds, without a restart. A JANUS_WEB_* variable set when
 * Janus started wins over its field, which is then shown locked. This
 * server itself, link-local and cloud metadata addresses are never read.
 */
export function WebPagesTab({ doc, onDirty }: ChatTabProps): ReactNode {
  // One edit per rule: two administrators can change different ones.
  const edits = useEdits<ChatWebPages>({ ...EMPTY, ...(doc.web_pages ?? {}) }, doc);
  const { draft, set } = edits;
  const [proxy, setProxy] = useState('');
  const [clearProxy, setClearProxy] = useState(false);
  // The saved proxy when a new one was typed, or its removal chosen.
  const [proxyWas, setProxyWas] = useState(doc.web_page_proxy ?? '');
  const save = useSaveChat({
    saved: (sent) => {
      edits.settle(sent.web_pages);
      if (sent.web_proxy) setProxy((p) => (p.trim() === sent.web_proxy ? '' : p));
      if (sent.web_proxy_clear) setClearProxy(false);
    },
    conflict: (now) => {
      edits.rebase({ ...EMPTY, ...(now.web_pages ?? {}) });
      setProxyWas(now.web_page_proxy ?? '');
    },
  });
  const locks = doc.web_page_locks ?? {};
  const policy = doc.web_page_policy;
  const proxyDirty = proxy.trim() !== '' || clearProxy;
  const dirty = edits.dirty || proxyDirty;
  useReportDirty(dirty, onDirty);
  return (
    <form
      className="stack"
      style={{ gap: 'var(--janus-space-5)' }}
      onSubmit={(e) => {
        e.preventDefault();
        const next: ChatAdminPatch = { base: {} };
        if (edits.dirty) {
          next.web_pages = edits.changes;
          next.base!.web_pages = edits.base;
        }
        if (proxy.trim()) next.web_proxy = proxy.trim();
        if (clearProxy) next.web_proxy_clear = true;
        if (proxyDirty) next.base!.web_page_proxy = proxyWas;
        save.mutate(next);
      }}
    >
      <section className="card stack" aria-labelledby="web-pages-title">
        <div className="row-between" style={{ alignItems: 'flex-start', gap: 'var(--janus-space-3)' }}>
          <div>
            <h2 id="web-pages-title" style={{ margin: 0 }}>
              Pages models can open
            </h2>
            <p className="small secondary" style={{ margin: '4px 0 0', maxWidth: '62ch' }}>
              When a model opens a link (Read web pages, deep research), Janus reads it for the model. By default only the public
              internet. Changes apply within a few seconds on every server, without a restart. This server itself, link-local and
              cloud metadata addresses are never opened, whatever is listed here.
            </p>
          </div>
          {policy ? (
            <Badge tone={policy.default ? 'neutral' : 'info'}>{policy.default ? 'Public internet only' : 'Custom'}</Badge>
          ) : null}
        </div>

        <h3 className="field-label" style={{ margin: 0 }}>
          Networks
        </h3>
        <ToggleRow
          label="Private networks and internal names"
          hint={
            lockNote(locks.allow_private) ??
            'Also open private ranges (10.x, 172.16–31.x, 192.168.x, 100.64.x, fc00::/7) and internal names such as intranet, .local, .internal, .lan and .svc.'
          }
          checked={locks.allow_private ? !!policy?.allow_private : draft.allow_private}
          disabled={!!locks.allow_private}
          onChange={(v) => set('allow_private', v)}
        />
        <ListField
          label="Only these networks"
          hint="IP addresses or CIDR blocks, one per line. When set, only these (plus private ranges if allowed above) can be opened and the public internet is no longer implied; add 0.0.0.0/0 and ::/0 to keep it."
          value={draft.allow_networks}
          locked={locks.allow_networks}
          shown={policy?.allow_networks ?? []}
          placeholder="10.20.0.0/16"
          onChange={(v) => set('allow_networks', v)}
        />
        <ListField
          label="Never these networks"
          hint="IP addresses or CIDR blocks that are never opened. These win over everything above."
          value={draft.deny_networks}
          locked={locks.deny_networks}
          shown={policy?.deny_networks ?? []}
          placeholder="10.20.9.0/24"
          onChange={(v) => set('deny_networks', v)}
        />

        <h3 className="field-label" style={{ margin: 0 }}>
          Sites
        </h3>
        <ListField
          label="Only these sites"
          hint="Domain names, one per line; each also covers its subdomains. When set, only these sites can be opened (links to bare IP addresses then need Only these networks)."
          value={draft.allow_domains}
          locked={locks.allow_domains}
          shown={policy?.allow_domains ?? []}
          placeholder="docs.example.com"
          onChange={(v) => set('allow_domains', v)}
        />
        <ListField
          label="Never these sites"
          hint="Domain names that are never opened, with their subdomains. These win over Only these sites."
          value={draft.deny_domains}
          locked={locks.deny_domains}
          shown={policy?.deny_domains ?? []}
          placeholder="secret.example.com"
          onChange={(v) => set('deny_domains', v)}
        />

        <h3 className="field-label" style={{ margin: 0 }}>
          Connection
        </h3>
        <Field label="Ports" hint={lockNote(locks.ports) ?? 'Comma-separated. Leave empty for 80, 443, 8080 and 8443.'}>
          <PortsInput
            value={locks.ports ? (policy?.ports ?? []).join(', ') : draft.ports.join(', ')}
            disabled={!!locks.ports}
            onChange={(v) => set('ports', v)}
          />
        </Field>
        <ToggleRow
          label="HTTPS only"
          hint={lockNote(locks.https_only) ?? 'Refuse http:// pages.'}
          checked={locks.https_only ? !!policy?.https_only : draft.https_only}
          disabled={!!locks.https_only}
          onChange={(v) => set('https_only', v)}
        />
        <Field
          label="Certificates trusted"
          hint={lockNote(locks.tls_trust) ?? 'Which certificate authorities may sign a site’s certificate.'}
        >
          <select
            className="select"
            aria-label="Certificates trusted"
            disabled={!!locks.tls_trust}
            value={locks.tls_trust ? (policy?.tls_trust ?? 'system') : draft.tls_trust || 'system'}
            onChange={(e) => set('tls_trust', e.target.value === 'system' ? '' : e.target.value)}
          >
            {Object.entries(TRUST).map(([v, l]) => (
              <option key={v} value={v}>
                {l}
              </option>
            ))}
          </select>
        </Field>
        <Field
          label="Web proxy"
          hint={
            lockNote(locks.proxy) ??
            (doc.web_page_proxy
              ? `Saved: ${doc.web_page_proxy}. Type a new address to replace it. With a proxy, every page goes through it and the proxy decides where names lead.`
              : 'Optional: an http://, https:// or socks5:// address. Every page then goes through it, and the proxy decides where names lead.')
          }
        >
          <input
            className="input mono"
            aria-label="Web proxy"
            disabled={!!locks.proxy || clearProxy}
            value={locks.proxy ? (policy?.proxy ?? '') : proxy}
            placeholder={doc.web_page_proxy || 'http://proxy.example:3128'}
            autoComplete="off"
            onChange={(e) => {
              if (!proxyDirty) setProxyWas(doc.web_page_proxy ?? '');
              setProxy(e.target.value);
            }}
          />
        </Field>
        {doc.web_page_proxy && !locks.proxy ? (
          <ToggleRow
            label="Remove the saved proxy"
            hint="Pages are then read directly."
            checked={clearProxy}
            onChange={(v) => {
              if (!proxyDirty) setProxyWas(doc.web_page_proxy ?? '');
              setClearProxy(v);
            }}
          />
        ) : null}
        {save.error ? (
          <p className="chat-error" role="alert" style={{ margin: 0 }}>
            {save.error.message}
          </p>
        ) : null}
      </section>
      <SaveBar
        doc={doc}
        busy={save.isPending}
        dirty={dirty}
        conflict={edits.conflict}
        onReset={() => {
          edits.discard();
          setProxy('');
          setClearProxy(false);
        }}
      />
      <WebPagePolicyCard policy={policy} />
    </form>
  );
}

function PortsInput({
  value,
  disabled,
  onChange,
}: {
  value: string;
  disabled: boolean;
  onChange: (v: string[]) => void;
}): ReactNode {
  const [text, setText] = useState(value);
  useEffect(() => {
    setText((t) => (splitEntries(t).join(',') === splitEntries(value).join(',') ? t : value));
  }, [value]);
  return (
    <input
      className="input mono"
      aria-label="Ports"
      disabled={disabled}
      value={text}
      placeholder="80, 443, 8080, 8443"
      onChange={(e) => {
        setText(e.target.value);
        onChange(splitEntries(e.target.value));
      }}
    />
  );
}

/** The rules in use right now: the saved settings and the variables together. */
export function WebPagePolicyCard({ policy }: { policy?: WebPagePolicy }): ReactNode {
  if (!policy) return null;
  const list = (v: string[]) => (v.length ? v.join(', ') : '—');
  return (
    <section className="card stack" aria-labelledby="web-page-policy-title">
      <div className="row-between" style={{ alignItems: 'flex-start', gap: 'var(--janus-space-3)' }}>
        <div>
          <h2 id="web-page-policy-title" style={{ margin: 0 }}>
            Rules in use now
          </h2>
          <p className="small secondary" style={{ margin: '4px 0 0', maxWidth: '62ch' }}>
            The saved rules above together with any JANUS_WEB_* variables set when Janus started.
          </p>
        </div>
        <Badge tone={policy.default ? 'neutral' : 'info'}>{policy.default ? 'Public internet only' : 'Custom'}</Badge>
      </div>
      <dl className="small" style={{ margin: 0 }} aria-label="Web page policy">
        <dt>Private networks and internal names</dt>
        <dd>{policy.allow_private ? 'Allowed' : 'Blocked'}</dd>
        <dt>Only these networks</dt>
        <dd className="mono">{list(policy.allow_networks)}</dd>
        <dt>Never these networks</dt>
        <dd className="mono">{list(policy.deny_networks)}</dd>
        <dt>Only these sites</dt>
        <dd className="mono">{list(policy.allow_domains)}</dd>
        <dt>Never these sites</dt>
        <dd className="mono">{list(policy.deny_domains)}</dd>
        <dt>Ports</dt>
        <dd className="mono">{policy.ports.join(', ')}</dd>
        <dt>Connection</dt>
        <dd>
          {policy.https_only ? 'HTTPS only' : 'HTTP and HTTPS'} ·{' '}
          {policy.proxy ? (
            <>
              through <span className="mono">{policy.proxy}</span> (the proxy decides where names lead)
            </>
          ) : (
            'direct'
          )}
        </dd>
        <dt>Certificates trusted</dt>
        <dd>{TRUST[policy.tls_trust] ?? policy.tls_trust}</dd>
      </dl>
    </section>
  );
}
