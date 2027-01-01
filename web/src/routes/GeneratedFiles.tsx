import { useEffect, useState, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api } from '../lib/api';
import { formatBytes, formatDate, formatDateTime } from '../lib/format';
import { AsyncSection, Badge, Field, useToast } from '../components/ui';
import { IconButton } from '../components/IconButton';

/** One generated file Janus keeps for the signed-in person. */
export interface MediaFile {
  id: string;
  kind: 'image' | 'video' | 'audio' | string;
  content_type: string;
  size_bytes: number;
  model_name: string;
  created_at: string;
  url: string;
  url_expires_at?: string;
  delete_at: string;
}

export interface MyMediaDocument {
  files: MediaFile[];
  used_bytes: number;
  cap_bytes: number;
  retention_days: number;
  store_files: boolean;
}

export interface MediaStorageSetting {
  store_files: boolean;
  retention_days: number;
  owner_cap_bytes: number;
  link_ttl_minutes: number;
  video_jobs: boolean;
}

export interface MediaOwnerUsage {
  owner_type: 'user' | 'service_token' | string;
  owner_id: string;
  name: string;
  files: number;
  bytes: number;
  oldest: string;
  newest: string;
  over_cap: boolean;
}

export interface AdminMediaDocument {
  setting: MediaStorageSetting;
  updated_at?: string;
  owners: MediaOwnerUsage[];
  total_bytes: number;
  total_files: number;
  max_object_bytes: number;
}

const GiB = 1024 ** 3;

/**
 * Settings → Files: images and videos Janus keeps for the person (images
 * asked for as links, finished self-hosted videos), with how much of their
 * limit they use. Over the limit, the oldest files are removed first.
 */
export function GeneratedFilesCard(): ReactNode {
  const queryClient = useQueryClient();
  const toast = useToast();
  const data = useQuery({ queryKey: ['me', 'media'], queryFn: () => api.get<MyMediaDocument>('/api/v1/me/media') });
  const remove = useMutation({
    mutationFn: (id: string) => api.del(`/api/v1/me/media/${encodeURIComponent(id)}`),
    onSuccess: () => {
      toast('File deleted.');
      void queryClient.invalidateQueries({ queryKey: ['me', 'media'] });
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });
  return (
    <section className="card" aria-labelledby="generated-files-heading">
      <div className="card-header">
        <h2 id="generated-files-heading">Generated files</h2>
      </div>
      <AsyncSection query={data}>
        {(doc) => {
          const percent = doc.cap_bytes > 0 ? Math.min(100, Math.round((doc.used_bytes / doc.cap_bytes) * 100)) : 0;
          return (
            <div className="stack">
              <p className="small secondary" style={{ margin: 0 }}>
                {formatBytes(doc.used_bytes)} of {formatBytes(doc.cap_bytes)} used ({percent}%). Files are kept for{' '}
                {doc.retention_days} days. When you go over the limit, your oldest files are removed first.
              </p>
              {!doc.store_files ? (
                <p className="small muted">Your administrator has turned off keeping generated files.</p>
              ) : null}
              {doc.files.length === 0 ? (
                <p className="small muted">
                  No files yet. Ask for images with response_format=url, or make a video with a self-hosted model.
                </p>
              ) : (
                <div className="table-wrap">
                  <table className="table">
                    <thead>
                      <tr>
                        <th scope="col">File</th>
                        <th scope="col">Kind</th>
                        <th scope="col">Model</th>
                        <th scope="col">Size</th>
                        <th scope="col">Made</th>
                        <th scope="col">Deleted on</th>
                        <th scope="col" aria-label="Actions" />
                      </tr>
                    </thead>
                    <tbody>
                      {doc.files.map((file) => (
                        <tr key={file.id}>
                          <th scope="row">
                            <a href={file.url} target="_blank" rel="noreferrer">
                              <code>{file.id}</code>
                            </a>
                          </th>
                          <td>
                            <Badge tone="neutral">{file.kind}</Badge>
                          </td>
                          <td>{file.model_name}</td>
                          <td>{formatBytes(file.size_bytes)}</td>
                          <td>{formatDateTime(file.created_at)}</td>
                          <td>{formatDate(file.delete_at)}</td>
                          <td>
                            <IconButton
                              icon="delete"
                              danger
                              label={`Delete ${file.id}`}
                              disabled={remove.isPending}
                              onClick={() => remove.mutate(file.id)}
                            />
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          );
        }}
      </AsyncSection>
    </section>
  );
}

interface MediaForm {
  storeFiles: boolean;
  retentionDays: string;
  capGiB: string;
  linkMinutes: string;
  videoJobs: boolean;
}

function mediaForm(s: MediaStorageSetting): MediaForm {
  return {
    storeFiles: s.store_files,
    retentionDays: String(s.retention_days),
    capGiB: String(Math.round((s.owner_cap_bytes / GiB) * 1000) / 1000),
    linkMinutes: String(s.link_ttl_minutes),
    videoJobs: s.video_jobs,
  };
}

/**
 * Settings → General card for generated media: whether Janus keeps generated
 * images and videos, for how long, how much per person, how long a signed
 * link works, and whether self-hosted video jobs run in Janus. Lists what
 * each person or service token keeps.
 */
export function MediaStorageCard(): ReactNode {
  const queryClient = useQueryClient();
  const toast = useToast();
  const data = useQuery({ queryKey: ['admin', 'media'], queryFn: () => api.get<AdminMediaDocument>('/api/v1/admin/media') });
  const stored = data.data?.setting;
  const [form, setForm] = useState<MediaForm | null>(null);
  useEffect(() => {
    if (data.data && form === null) setForm(mediaForm(data.data.setting));
  }, [data.data, form]);
  const save = useMutation({
    mutationFn: (f: MediaForm) =>
      api.put<AdminMediaDocument>('/api/v1/admin/media', {
        store_files: f.storeFiles,
        retention_days: Number(f.retentionDays),
        // The box shows a rounded number: an untouched one sends back the exact limit.
        owner_cap_bytes:
          stored && f.capGiB === mediaForm(stored).capGiB ? stored.owner_cap_bytes : Math.round(Number(f.capGiB) * GiB),
        link_ttl_minutes: Number(f.linkMinutes),
        video_jobs: f.videoJobs,
      }),
    onSuccess: (doc) => {
      queryClient.setQueryData(['admin', 'media'], doc);
      setForm(mediaForm(doc.setting));
      toast('Generated media settings saved.');
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });
  return (
    <section className="card" id="generated-media" aria-labelledby="generated-media-heading">
      <AsyncSection query={data}>
        {(doc) => {
          const f = form ?? mediaForm(doc.setting);
          const update = (patch: Partial<MediaForm>) => setForm({ ...f, ...patch });
          return (
            <div className="stack">
              <div>
                <h2 id="generated-media-heading" className="card-title" style={{ margin: 0 }}>
                  Generated media
                </h2>
                <p className="small secondary" style={{ margin: 'var(--janus-space-1) 0 0' }}>
                  Images people ask for as links and finished self-hosted videos are kept in file storage (encrypted) and served
                  from Janus links. Over the per-person limit, that person&apos;s oldest files are removed first. Files larger
                  than {formatBytes(doc.max_object_bytes)} (the file storage limit) are not kept: videos are then relayed from the
                  engine.
                </p>
              </div>
              <div className="grid grid-halves">
                <label className="row">
                  <input
                    type="checkbox"
                    checked={f.storeFiles}
                    onChange={(e) => update({ storeFiles: e.target.checked })}
                    aria-label="Keep generated files"
                  />
                  Keep generated files
                </label>
                <label className="row">
                  <input
                    type="checkbox"
                    checked={f.videoJobs}
                    onChange={(e) => update({ videoJobs: e.target.checked })}
                    aria-label="Run self-hosted video jobs in Janus"
                  />
                  Run self-hosted video jobs in Janus (bill when finished)
                </label>
                <Field label="Keep for (days)" hint="Default 90.">
                  <input
                    className="input"
                    type="number"
                    min={1}
                    max={3650}
                    aria-label="Keep for (days)"
                    value={f.retentionDays}
                    onChange={(e) => update({ retentionDays: e.target.value })}
                  />
                </Field>
                <Field label="Limit per person (GB)" hint="Default 2.">
                  <input
                    className="input"
                    type="number"
                    min={0.001}
                    step={0.5}
                    aria-label="Limit per person (GB)"
                    value={f.capGiB}
                    onChange={(e) => update({ capGiB: e.target.value })}
                  />
                </Field>
                <Field label="Signed links work for (minutes)" hint="Default 60, at most 7 days.">
                  <input
                    className="input"
                    type="number"
                    min={1}
                    max={10080}
                    aria-label="Signed links work for (minutes)"
                    value={f.linkMinutes}
                    onChange={(e) => update({ linkMinutes: e.target.value })}
                  />
                </Field>
              </div>
              <div className="row">
                <button type="button" className="btn btn-primary" disabled={save.isPending} onClick={() => save.mutate(f)}>
                  Save
                </button>
                <span className="small muted">
                  {doc.total_files} files, {formatBytes(doc.total_bytes)} kept in total
                </span>
              </div>
              {doc.owners.length > 0 ? (
                <div className="table-wrap">
                  <table className="table">
                    <thead>
                      <tr>
                        <th scope="col">Owner</th>
                        <th scope="col">Files</th>
                        <th scope="col">Size</th>
                        <th scope="col">Oldest</th>
                      </tr>
                    </thead>
                    <tbody>
                      {doc.owners.map((o) => (
                        <tr key={`${o.owner_type}:${o.owner_id}`}>
                          <th scope="row">
                            {o.name || o.owner_id}
                            {o.owner_type === 'service_token' ? ' (service token)' : ''}
                          </th>
                          <td>{o.files}</td>
                          <td>
                            {formatBytes(o.bytes)} {o.over_cap ? <Badge tone="warning">over limit</Badge> : null}
                          </td>
                          <td>{formatDate(o.oldest)}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              ) : null}
            </div>
          );
        }}
      </AsyncSection>
    </section>
  );
}
