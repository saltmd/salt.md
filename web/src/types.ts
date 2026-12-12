import type { Prefs } from './i18n';

export interface PageMeta {
  id: string;
  parentId: string | null;
  title: string;
  icon: string;
  cover: string;
  position: number;
  updatedAt: string;
  trashed: boolean;
  type: 'doc' | 'collection';
  props: Record<string, unknown>;
  workspaceId: string;
  ownerId: string;
  visibility: 'workspace' | 'private';
  isTemplate: boolean;
  tags: string[];
  description: string;
  snippet: string; // plain-text preview for the notes list (derived server-side)
  thumb: string; // first image URL, '' if none
  /** Only on a page in the trash: when it went, and — when the activity log can
   *  say — who sent it there, and whether that was an agent. */
  trashedAt?: string;
  trashedBy?: string;
  trashedByAgent?: boolean;
  /** The page carries a live public link (read-share or form-share). */
  shared?: boolean;
}

export interface Workspace {
  id: string;
  name: string;
  role: 'admin' | 'member' | 'viewer';
  icon: string;
  image: string;
  /** This account's own area — it belongs to the account, not the instance. */
  personal?: boolean;
  /** Every newly created account joins automatically (only the owner sets this). */
  autoJoin?: boolean;
  /** Working conventions the admin wrote down — agents get them over MCP, members read them here. */
  rules?: string;
  /** A pending rules draft (usually from an agent) — inert until an admin applies it. */
  // Empty means the default in both cases — 'open' and 'split'. There is no
  // third state, so nothing has to handle one.
  agentAccess?: string;
  treeMode?: string;
  rulesProposal?: string;
  rulesProposalBy?: string;
  rulesProposalAt?: string;
}

/** One entry of the file index (W125): a file plus the page carrying it. */
export interface SaltFile {
  /** Stored name — the segment behind /files/. */
  name: string;
  displayName: string;
  ext: string;
  size: number;
  createdAt: string;
  pageId: string;
  pageTitle: string;
  workspaceId: string;
}

export interface AuditEntry {
  id: number;
  createdAt: string;
  actorType: 'human' | 'agent' | 'system';
  actorName: string;
  action: string;
  pageId: string;
  detail: string;
  /** The server offers a take-back only where it recorded a before/after. */
  revertible?: boolean;
  pageTitle?: string;
}

export interface Page extends PageMeta {
  content: unknown[];
  createdAt: string;
  /** The generation of this body (server/docgen.go); absent from a server
   *  that predates it. */
  docGen?: number;
}

export interface SearchResult {
  id: string;
  title: string;
  icon: string;
  snippet: string;
}

export interface Backlink {
  id: string;
  title: string;
  icon: string;
}

export interface User {
  id: string;
  email: string;
  name: string;
  color: string;
  avatar: string;
  isAdmin: boolean;
  /** Instance role: the owner runs the instance, an admin manages people. */
  orgRole?: 'owner' | 'admin' | 'member';
  /** Deactivated: no sign-in, but everything stays attributable. */
  disabled?: boolean;
}

export interface Me {
  setupRequired: boolean;
  authenticated: boolean;
  user: User | null;
  version: string;
  // May non-admins create workspaces of their own? (instance setting, W97)
  allowUserWorkspaces?: boolean;
  /** Language and time preferences of this account (W112). Empty fields mean
   *  automatic — see server/prefs.go. */
  prefs?: Prefs;
}

/** An outbound webhook: salt.md calls this URL when something happens, so
 *  other tools do not have to keep asking. The secret is returned once, when
 *  it is created, and never again. */
export interface Webhook {
  id: string;
  url: string;
  events: string;
  active: boolean;
  createdAt: string;
  lastStatus: string;
  lastAt: string;
  secret?: string;
}

/** Workspaces from Microsoft groups (server/groupsync.go). */
export interface GroupMapping {
  groupId: string;
  /** Microsoft's name for the group, refreshed by every run; empty until one ran. */
  groupName: string;
  workspaceId: string;
  role: string;
}

/** One thing a sync run does or would do, named for people to read. */
export interface GroupSyncChange {
  kind: 'add' | 'role' | 'remove' | 'keep' | 'disable' | 'enable' | 'link' | 'create';
  userId: string;
  userName: string;
  email: string;
  workspaceId?: string;
  workspaceName?: string;
  role?: string;
  fromRole?: string;
  groups?: string[];
  /** Why an account goes off: blocked | deleted. */
  reason?: string;
}

export interface GroupSyncResult {
  at: string;
  applied: boolean;
  held: boolean;
  code?: string;
  error?: string;
  detail?: string;
  changes: GroupSyncChange[];
  managed: number;
  losing: number;
  counts?: Record<string, number>;
}

export interface GroupSyncConfig {
  enabled: boolean;
  tenant: string;
  signInTenant: string;
  clientId: string;
  secretSet: boolean;
  signInAppSet: boolean;
  ready: boolean;
  mappings: GroupMapping[];
  workspaces: { id: string; name: string }[];
  /** The roles a workspace knows, highest first: the server's list, so a new
   *  role appears here without a change to the interface. */
  roles: string[];
  state: GroupSyncResult;
  revoked: { workspaceId: string; workspaceName: string; userId: string; userName: string; revokedAt: string }[];
}

export interface Revision {
  id: string;
  createdAt: string;
  authorName: string;
  title: string;
}

export interface CommentAnchor {
  gen: number;
  quote: string;
  from: Record<string, unknown>;
  to: Record<string, unknown>;
}

export interface Comment {
  id: string;
  threadId: string;
  replyToId: string;
  deletedAt: string | null;
  blockId: string;
  authorId: string;
  authorName: string;
  body: string;
  createdAt: string;
  authorColor?: string;
  authorAvatar?: string;
  resolvedAt: string | null;
  anchor?: CommentAnchor;
  /** The agent that wrote it, when one did: a claim, shown beside the account
      that vouches for it (server/history.go). */
  agent?: string;
  agentLabel?: string;
}

// One entry of a page's raw trail. No resolvedAt, no editedAt and no author id
// to check against: nothing about it can change after it is written, which is
// the entire point (server/notelog.go).
export interface PageNote {
  id: string;
  body: string;
  author: string; // the account — verified
  agent?: string; // what an agent called itself — a claim
  label?: string;
  createdAt: string;
}

export interface ApiToken {
  id: string;
  name: string;
  scope: 'read' | 'write';
  workspaces: string[]; // empty = all the user's workspaces
  createdAt: string;
  lastUsedAt: string | null;
  lastUsedIp: string;
}

export type PropType =
  | 'text'
  | 'number'
  | 'select'
  | 'multiselect'
  | 'date'
  | 'checkbox'
  | 'checklist'
  | 'url'
  | 'person'
  | 'relation'
  | 'backrelation'
  | 'rollup'
  | 'formula'
  | 'lastActivity';

/** One sub-task of a checklist property. Progress is derived from these — a
    stored percentage would be a second truth to keep in sync. */
export interface ChecklistItem {
  id: string;
  text: string;
  done: boolean;
}

export interface PropOption {
  id: string;
  name: string;
  color: string;
}

export interface PropDef {
  id: string;
  name: string;
  type: PropType;
  options?: PropOption[];
  // relation: which collection this links to
  relationCollection?: string;
  // rollup: aggregate a target property over a relation
  rollupRelation?: string;
  rollupTarget?: string;
  rollupAgg?: 'sum' | 'count' | 'avg' | 'min' | 'max' | 'percent';
  // rollup: count/sum only the related rows meeting this condition — the
  // difference between "how many tasks" and "how many are done".
  rollupWhereProp?: string;
  rollupWhereOp?: 'is' | 'is_not' | 'is_empty' | 'is_not_empty' | 'contains';
  rollupWhereValue?: string;
  // Several values, for is / is_not. "Open" means neither done NOR discarded,
  // and one comparison cannot say that. Empty falls back to rollupWhereValue,
  // so conditions written before this keep their meaning exactly.
  rollupWhereValues?: string[];
  // backrelation: the other side of a relation someone else declared. Computed
  // at read time, never stored — see backrelationIDs in derived.go.
  backrelationCollection?: string;
  backrelationProp?: string;
  // formula: expression over other props, {propId} references
  formula?: string;
  // number/rollup/formula: render a numeric value as a plain number (default),
  // a progress bar, or a ring. numberMax is the value that = 100% (default 100).
  numberDisplay?: 'plain' | 'bar' | 'ring';
  numberMax?: number;
  // person (#11): several people may be picked, and the value is then a list
  // of them; and who may be picked at all, by user id — empty means every
  // member, which is how a person property has always behaved.
  personMultiple?: boolean;
  personPool?: string[];
  // date: offer a time of day beside the date ("2026-07-18T14:30"). Per value
  // the time stays optional; a date without one is all-day, as before. Values
  // never needed the setting to carry a time (an agent can write one), only
  // the interface did to offer it.
  dateTime?: boolean;
}

export type FilterOp =
  | 'is'
  | 'is_not'
  | 'contains'
  | 'gt'
  | 'lt'
  | 'between'
  | 'is_empty'
  | 'is_not_empty';

export interface Filter {
  property: string;
  op?: FilterOp; // default 'is'; legacy empty value = is_not_empty
  value: string;
  /** Several values for is/is_not — "class is none of A, H" as ONE condition
   *  rather than two rows that happen to sit next to each other. When present it
   *  replaces `value`; a filter never carries both. */
  values?: string[];
  /** Upper bound of `between`, inclusive. A range is value…value2. */
  value2?: string;
}

export interface Sort {
  property: string;
  dir: 'asc' | 'desc';
}

/** Every condition a view reads carries a `value`, even the ones whose question
 *  is asked through `values` (a set) or through nothing at all (is_empty). A
 *  filter without one is older than that convention or came from a client that
 *  did not know. The row matcher lowercases `value` for `contains` — which is
 *  where a missing one took a whole view down with "Cannot read properties of
 *  undefined" — so it is filled in once, here, before any view reads it. */
export function normalizeCollectionConfig(cfg: CollectionConfig): CollectionConfig {
  const withValue = (f: Filter): Filter => ((f as Filter | undefined)?.value === undefined ? { ...f, value: '' } : f);
  for (const view of cfg.views ?? []) {
    if (view.filters) view.filters = view.filters.map(withValue);
  }
  return cfg;
}

export interface ViewDef {
  id: string;
  name: string;
  type: 'table' | 'board' | 'list' | 'gallery' | 'calendar' | 'form' | 'timeline';
  groupBy?: string;
  dateProp?: string; // calendar/timeline view: date property (timeline: start)
  endDateProp?: string; // timeline view: optional end-date property (else 1-day bar)
  hidden?: string[]; // property ids hidden in this view
  filters?: Filter[];
  sort?: Sort | null;
  formTitle?: string; // form view: heading above the form
  formDesc?: string; // form view: description under the heading
  formSubmit?: string; // form view: submit-button label
  subItemProp?: string; // table view: a self-relation prop whose value = child rows (renders a tree)
  // table view: pixel widths the reader dragged, by property id ('__title' for
  // the name column). A column that is not in here sizes itself to its content;
  // only the ones somebody deliberately set are pinned. Stored on the VIEW, so
  // two views of the same database can be laid out for different jobs.
  colWidths?: Record<string, number>;
}

export interface CollectionConfig {
  schema: PropDef[];
  views: ViewDef[];
}

// Public form config served (unauthenticated) at /api/public/form/{token} —
// only the fillable field defs, never rows or the rest of the workspace.
export interface PublicFormConfig {
  title: string;
  icon: string;
  formTitle?: string;
  formDesc?: string;
  formSubmit?: string;
  schema: PropDef[];
}

// One item on the blueprint shelf (see server/library.go). Everything from
// `databases` down is READ OUT OF THE BLUEPRINT by the server, never written
// beside it — the preview built from this cannot promise something the
// blueprint does not contain.
export interface BlueprintEntry {
  id: string;
  title: string;
  tagline: string;
  icon: string;
  accent: string;
  tags: string[];
  price: string; // empty = free
  source: string; // 'built-in'
  databases: BlueprintDatabase[];
  rules: string;
}

export interface BlueprintDatabase {
  title: string;
  icon: string;
  description: string;
  props: BlueprintProp[];
  views: { name: string; type: string }[];
}

export interface BlueprintProp {
  name: string;
  type: string;
  options?: { name: string; color?: string }[];
}

// A connection an agent signed in for (server/oauth_provider.go). The counterpart
// to an API token, except it expires on its own and can be ended from here.
export interface OAuthGrant {
  id: string;
  clientName: string;
  scope: string;
  workspaces: string;
  createdAt: string;
  lastUsedAt: string | null;
  lastUsedIp: string;
}

/** What GET /api/update answers. Admins only — a member's browser gets a 403
 *  and the banner renders nothing. `available` is already the comparison's
 *  verdict, so the client never has to know how versions are ordered. */
export type UpdateInfo = {
  available: boolean;
  current: string;
  latest?: string;
  url?: string;
  checkedAt?: string;
  enabled: boolean;
};

export interface ReplyNotification {
  kind: string;
  id: number;
  pageId: string;
  pageTitle: string;
  workspaceName: string;
  commentId: string;
  threadId: string;
  actorName: string;
  actorColor: string;
  actorAvatar: string;
  /** Set when the reply came through an agent, as in the comment panel. */
  agent: string;
  agentLabel: string;
  /** The reply answered your own comment, not someone else's in your thread. */
  toYou: boolean;
  preview: string;
  createdAt: string;
  readAt: string | null;
}
export interface InboxPage {
  items: ReplyNotification[];
  unreadCount: number;
  through: number;
  nextCursor: number;
}
