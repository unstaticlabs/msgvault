import { filterDimensionLabel, filterValueLabel } from './labels';
import { HANDLING_LABELS } from './email-work';
import type { EntryRow, ExploreFilter } from './models';

export const MAILBOX_STATE_FILTERS = [
  {
    dimension: "inbox_state",
    label: "Provider Inbox",
    options: [
      { value: "inbox", label: "In Inbox" },
      { value: "outside", label: "Outside Inbox" },
      { value: "unknown", label: "Inbox unknown" },
    ],
  },
  {
    dimension: "read_state",
    label: "Provider read status",
    options: [
      { value: "unread", label: "Unread at provider" },
      { value: "read", label: "Read at provider" },
      { value: "unknown", label: "Read status unknown" },
    ],
  },
] as const;

export function mailboxStateLabel(dimension: string, value: string): string {
  return (
    MAILBOX_STATE_FILTERS.find(
      (filter) => filter.dimension === dimension,
    )?.options.find((option) => option.value === value)?.label ?? value
  );
}

export function providerMailboxStatus(
  row: EntryRow,
  filters: readonly ExploreFilter[] = [],
): string {
  if (
    row.kind !== "email" ||
    !["gmail", "imap", "msmail"].includes(row.source_type)
  )
    return "";
  const inboxState = row.inbox_state ?? "unknown";
  const readState = row.read_state ?? "unknown";
  const isSingleValueFilter = (dimension: string, value: string) => {
    const filter = filters.find((candidate) => candidate.dimension === dimension);
    return filter?.values.length === 1 && filter.values[0] === value;
  };
  const labels = [
    !isSingleValueFilter("inbox_state", inboxState)
      ? mailboxStateLabel("inbox_state", inboxState)
      : "",
    !isSingleValueFilter("read_state", readState)
      ? mailboxStateLabel("read_state", readState)
      : "",
  ].filter(Boolean);
  return labels.join(" · ");
}

export type MailboxDimension = 'inbox_state' | 'read_state';
const labels: Record<MailboxDimension, Record<string, string>> = {
  inbox_state: { inbox: 'In inbox', outside: 'Outside inbox', unknown: 'Inbox status unknown' },
  read_state: { read: 'Read', unread: 'Unread', unknown: 'Read status unknown' }
};
export function mailboxFilterValue(filters: ExploreFilter[], dimension: MailboxDimension): string {
  const values = filters.find((filter) => filter.dimension === dimension)?.values;
  return !values?.length ? '' : values.length === 1 ? values[0] : 'multiple';
}
export function mailboxFilterOptions(filters: ExploreFilter[], dimension: MailboxDimension) {
  return [
    { value: '', label: dimension === 'inbox_state' ? 'All inbox states' : 'All read states' },
    ...Object.entries(labels[dimension]).map(([value, label]) => ({ value, label })),
    ...(mailboxFilterValue(filters, dimension) === 'multiple' ? [{ value: 'multiple', label: 'Multiple states', disabled: true }] : [])
  ];
}
export function withMailboxFilter(filters: ExploreFilter[], dimension: MailboxDimension, value: string): ExploreFilter[] {
  const remaining = filters.filter((filter) => filter.dimension !== dimension);
  return value ? [...remaining, { dimension, values: [value] }] : remaining;
}
export function filterCaption(filter: ExploreFilter): string {
  if (filter.dimension === 'row_unit') return 'Related email grouped';
  if (filter.dimension === 'handling_state') return filter.values.map((value) => HANDLING_LABELS[value] ?? value).join(' or ');
  if (filter.dimension === 'inbox_state' || filter.dimension === 'read_state') {
    return filter.values.map((value) => labels[filter.dimension as MailboxDimension][value] ?? value).join(' or ');
  }
  return `${filterDimensionLabel(filter.dimension)}: ${filter.values.map((value) => filterValueLabel(filter.dimension, value)).join(', ')}`;
}
export function mailboxCaption(inboxState?: string, readState?: string): string {
  const read = labels.read_state[readState ?? 'unknown'] ?? labels.read_state.unknown;
  const inbox = labels.inbox_state[inboxState ?? 'unknown'] ?? labels.inbox_state.unknown;
  return `${read} · ${inbox}`;
}
