/**
 * Scheduled report delivery and run sharing: types, API calls and the plain
 * words the screens use. The server checks every person's access when it
 * sends; these helpers only describe what will happen.
 */
import { api } from './api';

const ROOT = '/api/v1/reports';

export type RecipientType = 'user' | 'team' | 'group';
export interface ReportRecipient {
  type: RecipientType;
  id: string;
  /** Current name, filled in by the server on read. */
  name?: string;
}
export type EmailFormat = 'link' | 'pdf' | 'xlsx' | 'csv';
export interface ReportScheduleDelivery {
  recipients: ReportRecipient[];
  in_app: boolean;
  email: boolean;
  email_format: EmailFormat;
  webhooks: string[];
}
export const emptyDelivery = (): ReportScheduleDelivery => ({
  recipients: [],
  in_app: false,
  email: false,
  email_format: 'link',
  webhooks: [],
});
/** Fills gaps in a plan from an older server or a partial mock. */
export function normalizeDelivery(d?: Partial<ReportScheduleDelivery> | null): ReportScheduleDelivery {
  return {
    recipients: d?.recipients ?? [],
    in_app: !!d?.in_app,
    email: !!d?.email,
    email_format: d?.email_format || 'link',
    webhooks: d?.webhooks ?? [],
  };
}
/** Comparable form of a plan (names are display only). */
export function deliveryKey(d: ReportScheduleDelivery): string {
  return JSON.stringify({
    r: d.recipients.map((r) => `${r.type}:${r.id}`),
    i: d.in_app,
    e: d.email,
    f: d.email ? d.email_format : 'link',
    w: d.webhooks,
  });
}

export interface WebhookChoice {
  id: string;
  name: string;
  kind: WebhookKind;
}
export type WebhookKind = 'slack' | 'teams' | 'json';
export interface DeliveryOptions {
  email_enabled: boolean;
  email_formats: EmailFormat[];
  webhooks: WebhookChoice[];
  attachment_max_mb: number;
  share_default_days: number;
  share_max_days: number;
  can_snapshot: boolean;
  pause_after_failures: number;
}
export function normalizeOptions(o?: Partial<DeliveryOptions> | null): DeliveryOptions {
  return {
    email_enabled: !!o?.email_enabled,
    email_formats: o?.email_formats?.length ? o.email_formats : ['link', 'xlsx', 'csv'],
    webhooks: o?.webhooks ?? [],
    attachment_max_mb: o?.attachment_max_mb || 10,
    share_default_days: o?.share_default_days || 7,
    share_max_days: o?.share_max_days || 30,
    can_snapshot: !!o?.can_snapshot,
    pause_after_failures: o?.pause_after_failures || 3,
  };
}
export const getDeliveryOptions = async () =>
  normalizeOptions(await api.get<Partial<DeliveryOptions>>(`${ROOT}/delivery-options`));

export interface RecipientCandidate {
  type: RecipientType;
  id: string;
  name: string;
  detail?: string;
}
export const searchRecipients = async (type: RecipientType, q: string) =>
  (await api.get<{ recipients?: RecipientCandidate[] }>(`${ROOT}/recipients?type=${type}&q=${encodeURIComponent(q)}`))
    .recipients ?? [];

export type DeliveryStatus = 'pending' | 'sending' | 'sent' | 'no_access' | 'failed';
export interface DeliveryRow {
  id: string;
  schedule_id: string;
  run_id: string;
  channel: 'in_app' | 'email' | 'webhook';
  recipient_type: 'user' | 'destination';
  recipient_id: string;
  recipient_label: string;
  email_format?: string;
  status: DeliveryStatus;
  attempts: number;
  next_attempt_at: string | null;
  error: string;
  detail: string;
  sent_at: string | null;
  created_at: string;
}
export interface ScheduleRunHistory {
  run_id: string;
  status: string;
  error: string;
  created_at: string;
  completed_at: string | null;
  delivery_status: '' | 'pending' | 'sent' | 'partial' | 'failed';
  deliveries: DeliveryRow[];
}
export const getScheduleHistory = (id: string) =>
  api.get<{ next_run_at: string | null; runs: ScheduleRunHistory[] }>(`${ROOT}/schedules/${encodeURIComponent(id)}/history`);
export const resumeSchedule = (id: string) => api.post(`${ROOT}/schedules/${encodeURIComponent(id)}/resume`, {});
export const resendDelivery = (id: string) => api.post(`${ROOT}/deliveries/${encodeURIComponent(id)}/resend`, {});

export const channelLabel: Record<DeliveryRow['channel'], string> = {
  in_app: 'In the app',
  email: 'Email',
  webhook: 'Webhook',
};
export function deliveryStatusLabel(d: Pick<DeliveryRow, 'status' | 'attempts'>): string {
  switch (d.status) {
    case 'sent':
      return 'Sent';
    case 'no_access':
      return 'Not sent: no access';
    case 'sending':
      return 'Sending';
    case 'failed':
      return 'Failed';
    default:
      return d.attempts > 0 ? 'Trying again soon' : 'Waiting to send';
  }
}
export function deliveryStatusTone(status: DeliveryStatus): 'success' | 'warning' | 'danger' | 'neutral' {
  if (status === 'sent') return 'success';
  if (status === 'failed') return 'danger';
  if (status === 'no_access') return 'warning';
  return 'neutral';
}
export const runDeliveryLabel: Record<ScheduleRunHistory['delivery_status'], string> = {
  '': 'Owner only',
  pending: 'Sending',
  sent: 'Delivered',
  partial: 'Some deliveries failed',
  failed: 'Nothing could be delivered',
};
export const formatLabel: Record<EmailFormat, string> = {
  link: 'Link only',
  pdf: 'PDF file',
  xlsx: 'Excel file',
  csv: 'CSV file',
};

/** "a PDF file", "an Excel file", "a CSV file". */
export function formatWithArticle(f: EmailFormat): string {
  const label = formatLabel[f];
  return `${/^[AEIOU]/.test(label) ? 'an' : 'a'} ${label}`;
}

/** One line describing a plan, for the schedule list. */
export function describeDelivery(d: ReportScheduleDelivery, webhookNames: Record<string, string> = {}): string {
  const ways: string[] = [];
  if (d.in_app) ways.push('in the app');
  if (d.email) ways.push(d.email_format === 'link' ? 'by email' : `by email with ${formatWithArticle(d.email_format)}`);
  const people = d.recipients.length;
  const parts: string[] = [];
  if (people && ways.length) parts.push(`Tells ${people === 1 ? '1 recipient' : `${people} recipients`} ${ways.join(' and ')}`);
  for (const id of d.webhooks) parts.push(`Posts to ${webhookNames[id] ?? 'a removed webhook'}`);
  return parts.length ? parts.join(' · ') : 'Only you are told, in the app';
}

// ---- Sharing -------------------------------------------------------------

export type ShareTarget = 'user' | 'team' | 'organization';
export interface ReportShare {
  id: string;
  run_id: string;
  created_by: string;
  created_by_name: string;
  target_type: ShareTarget;
  target_id: string;
  target_name: string;
  snapshot: boolean;
  expires_at: string;
  created_at: string;
  revoked_at: string | null;
  report_name?: string;
}
export const listShares = async (runID: string) =>
  (await api.get<{ shares?: ReportShare[] }>(`${ROOT}/runs/${encodeURIComponent(runID)}/shares`)).shares ?? [];
export const createShare = (
  runID: string,
  body: { target_type: ShareTarget; target_id: string; days: number; snapshot: boolean },
) => api.post<{ share: ReportShare }>(`${ROOT}/runs/${encodeURIComponent(runID)}/shares`, body);
export const revokeShare = (id: string) => api.del(`${ROOT}/shares/${encodeURIComponent(id)}`);
export const sharedWithMe = async () => (await api.get<{ shares?: ReportShare[] } | undefined>(`${ROOT}/shared`))?.shares ?? [];

/** Up to four expiry choices within the server's limit, default first. */
export function shareDayChoices(defaultDays: number, maxDays: number): number[] {
  const set = new Set<number>([defaultDays, 1, 7, 30, maxDays].filter((d) => d >= 1 && d <= maxDays));
  return [...set].sort((a, b) => a - b);
}
export function daysLabel(n: number): string {
  return n === 1 ? '1 day' : `${n} days`;
}

// ---- Administration ---------------------------------------------------------

export interface DeliverySettings {
  pause_after_failures: number;
  max_attempts: number;
  attachment_max_mb: number;
  share_default_days: number;
  share_max_days: number;
  webhook_allow_private: boolean;
}
export interface EmailStatus {
  configured: boolean;
  host: string;
  port: number;
  from: string;
  auth: boolean;
  security: string;
}
export interface WebhookDestination {
  id: string;
  name: string;
  kind: WebhookKind;
  url_hint: string;
  created_at: string;
  last_test_at: string | null;
  last_test_error: string;
}
const ADMIN = '/api/v1/admin/reports';
export const getDeliverySettings = () =>
  api.get<{ settings: DeliverySettings; defaults: DeliverySettings; email: EmailStatus; pdf_available: boolean }>(
    `${ADMIN}/delivery`,
  );
export const saveDeliverySettings = (v: DeliverySettings) => api.put<{ settings: DeliverySettings }>(`${ADMIN}/delivery`, v);
export const sendTestEmail = () => api.post<{ sent_to: string }>(`${ADMIN}/delivery/test-email`, {});
export const listWebhooks = async () => (await api.get<{ webhooks?: WebhookDestination[] }>(`${ADMIN}/webhooks`)).webhooks ?? [];
export const addWebhook = (v: { name: string; kind: WebhookKind; url: string }) =>
  api.post<{ webhook: WebhookDestination }>(`${ADMIN}/webhooks`, v);
export const removeWebhook = (id: string) => api.del(`${ADMIN}/webhooks/${encodeURIComponent(id)}`);
export const testWebhook = (id: string) => api.post<{ ok: boolean }>(`${ADMIN}/webhooks/${encodeURIComponent(id)}/test`, {});
export const webhookKindLabel: Record<WebhookKind, string> = {
  slack: 'Slack',
  teams: 'Microsoft Teams',
  json: 'Other (JSON)',
};
