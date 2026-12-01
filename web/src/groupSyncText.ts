import { plural, t } from './i18n';
import type { GroupSyncChange } from './types';

// What the group sync did, said in the reader's language (server/groupsync.go).
//
// The server writes its log entries as data, not sentences: a sentence written
// there would be English for everybody. Two shapes come out of it. The
// settings list a planned run as whole sentences ("Ada joins Documentation as
// Member"); the activity log already says what happened in its own words ("gave
// a workspace:"), so there the detail is only the facts, and repeating the verb
// would say everything twice.

/** A workspace role by name. A role this build does not know yet shows as it
 *  came, rather than as nothing. */
export function roleName(role: string): string {
  switch (role) {
    case 'admin':
      return t('Admin');
    case 'member':
      return t('Member');
    case 'viewer':
      return t('Viewer');
  }
  return role;
}

function through(groups?: string[]): string {
  return groups && groups.length ? ' · ' + t('through {groups}', { groups: groups.join(', ') }) : '';
}

function noLonger(groups?: string[]): string {
  return groups && groups.length ? ' · ' + t('no longer in {groups}', { groups: groups.join(', ') }) : '';
}

function why(reason?: string): string {
  return reason === 'deleted' ? t('deleted in Microsoft') : t('blocked in Microsoft');
}

/** One planned change as a sentence, for the settings. */
export function describeChange(c: GroupSyncChange): string {
  const who = c.userName || c.email;
  switch (c.kind) {
    case 'add':
      return t('{name} joins {workspace} as {role}', { name: who, workspace: c.workspaceName ?? '', role: roleName(c.role ?? '') }) + through(c.groups);
    case 'role':
      return (
        t('{name} becomes {role} in {workspace} (was {from})', {
          name: who,
          workspace: c.workspaceName ?? '',
          role: roleName(c.role ?? ''),
          from: roleName(c.fromRole ?? ''),
        }) + through(c.groups)
      );
    case 'remove':
      return t('{name} leaves {workspace}', { name: who, workspace: c.workspaceName ?? '' }) + noLonger(c.groups);
    case 'disable':
      return t('{name} is deactivated', { name: who }) + ' · ' + why(c.reason);
    case 'enable':
      return t('{name} is reactivated', { name: who }) + ' · ' + t('unblocked in Microsoft');
    case 'link':
      return t('{name} is linked to their Microsoft account', { name: who });
    case 'create':
      return t('{name} got an account at the first sign-in', { name: who });
  }
  return who;
}

type Detail = {
  user?: string;
  workspace?: string;
  role?: string;
  from?: string;
  groups?: string[];
  reason?: string;
  count?: number;
  mappings?: number;
  enabled?: boolean;
};

/** The detail of a group sync entry in the activity log: the facts, joined, or
 *  null when the entry is not one (the log then shows it the way it shows
 *  every other). */
export function describeGroupAudit(action: string, detail: string): string | null {
  if (!action.startsWith('group_')) return null;
  let d: Detail;
  try {
    d = JSON.parse(detail) as Detail;
  } catch {
    return null;
  }
  const who = d.user ?? '';
  const where = d.workspace ? ' · ' + d.workspace : '';
  switch (action) {
    case 'group_member_added':
      return who + where + ' · ' + roleName(d.role ?? '') + through(d.groups);
    case 'group_member_role':
      return who + where + ' · ' + roleName(d.from ?? '') + ' → ' + roleName(d.role ?? '') + through(d.groups);
    case 'group_member_removed':
      return who + where + noLonger(d.groups);
    case 'group_account_disabled':
      return who + ' · ' + why(d.reason);
    case 'group_account_enabled':
      return who + ' · ' + t('unblocked in Microsoft');
    case 'group_account_created':
      return who;
    case 'group_account_linked':
      return d.reason === 'changed' ? who + ' · ' + t('now a different Microsoft account') : who;
    case 'group_sync_held':
      return plural(d.count ?? 0, '{n} person would have lost access at once', '{n} people would have lost access at once');
    case 'group_sync_configured':
      return plural(d.mappings ?? 0, '{n} mapping', '{n} mappings') + ' · ' + (d.enabled ? t('switched on') : t('switched off'));
    case 'group_revocation_lifted':
      return who + where;
  }
  return null;
}
