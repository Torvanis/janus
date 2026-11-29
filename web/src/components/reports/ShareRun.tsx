import { useCallback, useState, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Badge, Drawer } from '../ui';
import { LookupInput, type LookupOption } from '../LookupInput';
import {
  createShare,
  daysLabel,
  getDeliveryOptions,
  listShares,
  revokeShare,
  searchRecipients,
  shareDayChoices,
  sharedWithMe,
  type ReportShare,
  type ShareTarget,
} from '../../lib/reportDelivery';
import './delivery.css';

function problem(error: unknown): string {
  return error instanceof Error ? error.message : 'Something went wrong. Try again.';
}
const day = (iso: string) => new Date(iso).toLocaleDateString('en-US', { dateStyle: 'medium' });

/** Shown above a run opened through a share: who shared it, until when, snapshot or not. */
export function SharedRunNote({ share }: { share?: ReportShare | null }): ReactNode {
  if (!share) return null;
  return (
    <p className="delivery-shared-note" role="note">
      Shared with you by {share.created_by_name || 'a colleague'} until {day(share.expires_at)}.{' '}
      {share.snapshot ? (
        <>
          <Badge tone="info">Snapshot</Badge> An administrator shared this exact result, so you see all of it.
        </>
      ) : null}
    </p>
  );
}

/**
 * The run reader's Share button and sheet: share a finished run with a
 * person, a team or everyone, for a number of days; administrators may share
 * a snapshot. Lists active shares with Stop sharing.
 */
export function ShareRunButton({
  runID,
  complete,
  canShare,
}: {
  runID: string;
  complete: boolean;
  canShare: boolean;
}): ReactNode {
  const [open, setOpen] = useState(false);
  if (!canShare || !complete) return null;
  return (
    <>
      <button type="button" className="btn btn-ghost" onClick={() => setOpen(true)}>
        Share
      </button>
      {open && <ShareSheet runID={runID} onClose={() => setOpen(false)} />}
    </>
  );
}

const targetLabel: Record<ShareTarget, string> = { user: 'A person', team: 'A team', organization: 'Everyone' };

function ShareSheet({ runID, onClose }: { runID: string; onClose: () => void }): ReactNode {
  const client = useQueryClient();
  const options = useQuery({ queryKey: ['reports', 'delivery-options'], queryFn: getDeliveryOptions });
  const shares = useQuery({ queryKey: ['reports', 'shares', runID], queryFn: () => listShares(runID) });
  const [target, setTarget] = useState<ShareTarget>('user');
  const [picked, setPicked] = useState<string[]>([]);
  const [days, setDays] = useState(0);
  const [snapshot, setSnapshot] = useState(false);
  const [notice, setNotice] = useState('');
  const opts = options.data;
  const chosenDays = days || opts?.share_default_days || 7;
  const search = useCallback(
    async (q: string): Promise<LookupOption[]> =>
      target === 'organization'
        ? []
        : (await searchRecipients(target, q)).map((c) => ({ id: c.id, label: c.name, detail: c.detail })),
    [target],
  );
  const create = useMutation({
    mutationFn: () =>
      createShare(runID, {
        target_type: target,
        target_id: picked[0] ?? '',
        days: chosenDays,
        snapshot: snapshot && !!opts?.can_snapshot,
      }),
    onSuccess: ({ share }) => {
      setNotice(`Shared with ${share.target_name || 'them'} until ${day(share.expires_at)}.`);
      setPicked([]);
      setSnapshot(false);
      void client.invalidateQueries({ queryKey: ['reports', 'shares', runID] });
    },
  });
  const revoke = useMutation({
    mutationFn: (id: string) => revokeShare(id),
    onSuccess: () => {
      setNotice('Sharing stopped.');
      void client.invalidateQueries({ queryKey: ['reports', 'shares', runID] });
    },
  });
  const ready = target === 'organization' || picked.length === 1;
  return (
    <Drawer
      open
      onClose={onClose}
      title="Share this report"
      description="People see it only if their own access covers all of its data."
      footer={
        <div className="row">
          <button type="button" className="btn" onClick={onClose}>
            Done
          </button>
          <button
            type="button"
            className="btn btn-primary"
            disabled={!ready || create.isPending}
            onClick={() => {
              setNotice('');
              create.mutate();
            }}
          >
            Share
          </button>
        </div>
      }
    >
      <div className="stack delivery-share">
        <div className="delivery-kind" role="group" aria-label="Share with">
          {(['user', 'team', 'organization'] as ShareTarget[]).map((k) => (
            <button
              key={k}
              type="button"
              className={`btn btn-sm ${target === k ? 'btn-primary' : 'btn-ghost'}`}
              aria-pressed={target === k}
              onClick={() => {
                setTarget(k);
                setPicked([]);
              }}
            >
              {targetLabel[k]}
            </button>
          ))}
        </div>
        {target !== 'organization' ? (
          <LookupInput
            key={target}
            label={target === 'user' ? 'Person' : 'Team'}
            value={picked}
            onChange={(next) => setPicked(next.slice(-1))}
            search={search}
            placeholder={target === 'user' ? 'Type a name' : 'Type a team name'}
          />
        ) : (
          <p className="secondary small">Everyone who signs in can open it, if their own access covers its data.</p>
        )}
        <label className="field">
          <span className="field-label">Available for</span>
          <select
            className="input"
            aria-label="Available for"
            value={chosenDays}
            onChange={(e) => setDays(Number(e.target.value))}
          >
            {shareDayChoices(opts?.share_default_days ?? 7, opts?.share_max_days ?? 30).map((d) => (
              <option key={d} value={d}>
                {daysLabel(d)}
              </option>
            ))}
          </select>
        </label>
        {opts?.can_snapshot && (
          <label className="row delivery-snapshot">
            <input type="checkbox" checked={snapshot} onChange={(e) => setSnapshot(e.target.checked)} />
            <span>
              Share a snapshot
              <span className="secondary small delivery-snapshot-hint">
                They see this exact result even where their own access is narrower. This is recorded in the audit log.
              </span>
            </span>
          </label>
        )}
        {create.error ? <p role="alert">{problem(create.error)}</p> : null}
        {notice && <p role="status">{notice}</p>}
        <section aria-label="Active shares" className="stack">
          <h3>Shared with</h3>
          {shares.isLoading && <p className="secondary small">Loading…</p>}
          {shares.error ? (
            <p role="alert" className="small">
              {problem(shares.error)}{' '}
              <button type="button" className="btn btn-sm" onClick={() => void shares.refetch()}>
                Try again
              </button>
            </p>
          ) : null}
          {shares.data && shares.data.length === 0 && <p className="secondary small">Not shared yet.</p>}
          <ul className="delivery-share-list">
            {(shares.data ?? []).map((s) => (
              <li key={s.id}>
                <span>
                  {s.target_name || 'Removed'} {s.snapshot && <Badge tone="info">Snapshot</Badge>}
                  <span className="secondary small"> · until {day(s.expires_at)}</span>
                </span>
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={revoke.isPending}
                  aria-label={`Stop sharing with ${s.target_name || 'them'}`}
                  onClick={() => revoke.mutate(s.id)}
                >
                  Stop sharing
                </button>
              </li>
            ))}
          </ul>
          {revoke.error ? <p role="alert">{problem(revoke.error)}</p> : null}
        </section>
      </div>
    </Drawer>
  );
}

/**
 * Library list of finished runs other people shared with the caller. Hidden
 * while there are none, so the library stays calm.
 */
export function SharedWithMe({ onOpen }: { onOpen: (runID: string) => void }): ReactNode {
  const shares = useQuery({ queryKey: ['reports', 'shared-with-me'], queryFn: sharedWithMe });
  if (shares.error) {
    return (
      <section className="card stack" aria-labelledby="shared-with-me">
        <h2 id="shared-with-me">Shared with me</h2>
        <p role="alert" className="small">
          {problem(shares.error)}{' '}
          <button type="button" className="btn btn-sm" onClick={() => void shares.refetch()}>
            Try again
          </button>
        </p>
      </section>
    );
  }
  const list = shares.data ?? [];
  if (!list.length) return null;
  return (
    <section className="card stack" aria-labelledby="shared-with-me">
      <h2 id="shared-with-me">Shared with me</h2>
      <ul className="delivery-share-list">
        {list.map((s) => (
          <li key={s.id}>
            <span>
              <strong>{s.report_name || 'Shared report'}</strong> {s.snapshot && <Badge tone="info">Snapshot</Badge>}
              <span className="secondary small">
                {' '}
                · from {s.created_by_name || 'a colleague'} · until {day(s.expires_at)}
              </span>
            </span>
            <button
              type="button"
              className="btn btn-sm"
              aria-label={`Open ${s.report_name || 'shared report'} from ${s.created_by_name || 'a colleague'}`}
              onClick={() => onOpen(s.run_id)}
            >
              Open
            </button>
          </li>
        ))}
      </ul>
    </section>
  );
}
