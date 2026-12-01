import { useEffect, useRef, useState, type MutableRefObject } from 'react';
import { api } from '../api';
import { formatMoment } from '../format';
import { plural, t } from '../i18n';
import { serverMessage } from '../serverErrors';
import { toast } from '../toast';
import type { GroupSyncConfig, GroupSyncResult } from '../types';
import { describeChange, roleName } from '../groupSyncText';

// The "Groups" tab of the instance settings: which Microsoft group gives which
// workspace with which role (server/groupsync.go). The owner's alone; the
// server refuses everybody else.
//
// The mappings are a draft until saved. The dialog's own Save button saves
// them too (through `saveRef`), and "Check now" saves first, so the list it
// shows is the list that will run.

type Row = { groupId: string; workspaceId: string; role: string };

const GUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export default function GroupSyncPanel({ saveRef }: { saveRef: MutableRefObject<(() => Promise<boolean>) | null> }) {
  const [cfg, setCfg] = useState<GroupSyncConfig | null>(null);
  const [loadErr, setLoadErr] = useState('');
  const [enabled, setEnabled] = useState(false);
  const [tenant, setTenant] = useState('');
  const [clientId, setClientId] = useState('');
  const [secret, setSecret] = useState('');
  const [rows, setRows] = useState<Row[]>([]);
  const [dirty, setDirty] = useState(false);
  const [busy, setBusy] = useState<'' | 'save' | 'check' | 'run'>('');
  const [result, setResult] = useState<GroupSyncResult | null>(null);
  const [runErr, setRunErr] = useState('');

  const adopt = (c: GroupSyncConfig) => {
    setCfg(c);
    setEnabled(c.enabled);
    setTenant(c.tenant);
    setClientId(c.clientId);
    setSecret('');
    setRows(c.mappings.map((m) => ({ groupId: m.groupId, workspaceId: m.workspaceId, role: m.role })));
    setDirty(false);
  };

  useEffect(() => {
    void api
      .groupSync()
      .then(adopt)
      .catch((e) => setLoadErr((e as Error).message || t('Loading failed')));
  }, []);

  const save = async (): Promise<boolean> => {
    if (!cfg || !dirty) return true;
    const filled = rows.filter((r) => r.groupId.trim() || r.workspaceId);
    try {
      adopt(
        await api.saveGroupSync({
          enabled,
          tenant: tenant.trim(),
          clientId: clientId.trim(),
          secret: secret || undefined,
          mappings: filled.map((r) => ({ groupId: r.groupId.trim(), workspaceId: r.workspaceId, role: r.role })),
        }),
      );
      return true;
    } catch (e) {
      toast((e as Error).message || t('Saving failed'));
      return false;
    }
  };
  // The latest save, for the dialog's Save button.
  const latest = useRef(save);
  latest.current = save;
  useEffect(() => {
    saveRef.current = () => latest.current();
    return () => {
      saveRef.current = null;
    };
  }, [saveRef]);

  const run = async (apply: boolean) => {
    setBusy(apply ? 'run' : 'check');
    setRunErr('');
    try {
      if (!(await save())) return;
      const res = await api.runGroupSync(apply);
      setResult(res);
      if (apply) adopt(await api.groupSync());
    } catch (e) {
      setRunErr((e as Error).message || t('The group sync failed. Nothing was changed.'));
    } finally {
      setBusy('');
    }
  };

  if (loadErr) return <div className="login-error">{loadErr}</div>;
  if (!cfg) return <div className="dialog-hint">{t('Loading…')}</div>;

  const edit = <K extends keyof Row>(i: number, k: K, v: Row[K]) => {
    setRows((prev) => prev.map((r, j) => (j === i ? { ...r, [k]: v } : r)));
    setDirty(true);
  };
  const nameOf = (groupId: string) =>
    cfg.mappings.find((m) => m.groupId.toLowerCase() === groupId.trim().toLowerCase())?.groupName ?? '';
  const signInGUID = GUID.test(cfg.signInTenant) ? cfg.signInTenant : '';
  // Whether the draft could run: checking saves it first, so the button need
  // not wait for a save and a reopened dialog.
  const draftReady =
    (GUID.test(tenant.trim()) || (!tenant.trim() && signInGUID !== '')) &&
    (clientId.trim() ? secret !== '' || cfg.secretSet : cfg.signInAppSet);
  const state = cfg.state;
  const counts = state.counts ?? {};
  const countLine = [
    counts.add ? plural(counts.add, '{n} workspace given', '{n} workspaces given') : '',
    counts.remove ? plural(counts.remove, '{n} workspace taken away', '{n} workspaces taken away') : '',
    counts.role ? plural(counts.role, '{n} role changed', '{n} roles changed') : '',
    counts.disable ? plural(counts.disable, '{n} account deactivated', '{n} accounts deactivated') : '',
    counts.enable ? plural(counts.enable, '{n} account reactivated', '{n} accounts reactivated') : '',
    counts.keep ? plural(counts.keep, '{n} last admin kept', '{n} last admins kept') : '',
  ]
    .filter(Boolean)
    .join(' · ');

  return (
    <>
      <h3>{t('Workspaces from Microsoft groups')}</h3>
      <p className="dialog-hint settings-hint">
        {t(
          'People get the workspaces of the groups they are in, with the role chosen here. What you set by hand always stays: a role you changed, a workspace you gave or took away. Leaving a group takes away only what the group gave. A blocked or deleted Microsoft account deactivates its account here.',
        )}
      </p>
      <p className="dialog-hint settings-hint">
        {t(
          'The sync runs at every Microsoft sign-in and every 15 minutes. While it is on, an account is created at the first Microsoft sign-in only for members of a mapped group, whatever the registration policy says.',
        )}
      </p>
      <label className="check-label">
        <input
          type="checkbox"
          checked={enabled}
          onChange={(e) => {
            setEnabled(e.target.checked);
            setDirty(true);
          }}
        />
        {t('Keep workspaces in step with the groups')}
      </label>

      <div className="pa-card">
        <strong>{t('Directory')}</strong>
        <label>{t('Directory (tenant) ID')}</label>
        <input
          className="prop-input"
          placeholder={signInGUID || '00000000-0000-0000-0000-000000000000'}
          value={tenant}
          onChange={(e) => {
            setTenant(e.target.value);
            setDirty(true);
          }}
        />
        <p className="dialog-hint settings-hint">
          {t('The ID, not a domain. Empty: the tenant of the Microsoft sign-in, when that is an ID.')}
        </p>
        <label>{t('Client ID (application ID)')}</label>
        <input
          className="prop-input"
          placeholder="00000000-0000-…"
          value={clientId}
          onChange={(e) => {
            setClientId(e.target.value);
            setDirty(true);
          }}
        />
        <label>{t('Client secret')}</label>
        <input
          className="prop-input"
          type="password"
          placeholder={cfg.secretSet ? t('•••••• (stored)') : t('secret value')}
          value={secret}
          onChange={(e) => {
            setSecret(e.target.value);
            setDirty(true);
          }}
        />
        <p className="dialog-hint settings-hint">
          {t(
            'An app registration of its own, single tenant, with the Microsoft Graph application permissions GroupMember.Read.All and User.Read.All and admin consent. Both only read. Left empty, the app of the Microsoft sign-in is used, which then holds the right to read your whole directory.',
          )}
        </p>
        {!draftReady && (
          <p className="dialog-hint settings-hint pa-warn">
            {t('Not ready yet: the sync needs the directory ID and an app with its secret.')}
          </p>
        )}
      </div>

      <h3>{t('Group, workspace, role')}</h3>
      {rows.length === 0 && <div className="dialog-hint">{t('No mapping yet.')}</div>}
      {rows.map((r, i) => (
        <div key={i} className="group-map-row">
          <div className="group-map-group">
            <input
              className="prop-input"
              placeholder={t('Group object ID')}
              aria-label={t('Group object ID')}
              value={r.groupId}
              onChange={(e) => edit(i, 'groupId', e.target.value)}
            />
            {nameOf(r.groupId) && <span className="dialog-hint">{nameOf(r.groupId)}</span>}
            {r.groupId.trim() && !GUID.test(r.groupId.trim()) && (
              <span className="dialog-hint pa-warn">{t('An object ID looks like 00000000-0000-0000-0000-000000000000.')}</span>
            )}
          </div>
          <select
            className="prop-select"
            aria-label={t('Workspace')}
            value={r.workspaceId}
            onChange={(e) => edit(i, 'workspaceId', e.target.value)}
          >
            <option value="">{t('Choose a workspace')}</option>
            {cfg.workspaces.map((w) => (
              <option key={w.id} value={w.id}>
                {w.name}
              </option>
            ))}
          </select>
          <select className="prop-select" aria-label={t('Role')} value={r.role} onChange={(e) => edit(i, 'role', e.target.value)}>
            {cfg.roles.map((role) => (
              <option key={role} value={role}>
                {roleName(role)}
              </option>
            ))}
          </select>
          <button
            className="icon-btn danger"
            title={t('Remove')}
            aria-label={t('Remove')}
            onClick={() => {
              setRows((prev) => prev.filter((_, j) => j !== i));
              setDirty(true);
            }}
          >
            ×
          </button>
        </div>
      ))}
      <div className="agent-addresses-actions">
        <button
          className="btn-sm"
          onClick={() => {
            setRows((prev) => [...prev, { groupId: '', workspaceId: '', role: cfg.roles.includes('member') ? 'member' : cfg.roles[0] }]);
            setDirty(true);
          }}
        >
          {t('Add a mapping')}
        </button>
      </div>

      <h3>{t('Run')}</h3>
      <div className="agent-addresses-actions group-sync-run">
        <button className="btn" disabled={busy !== '' || !draftReady} onClick={() => void run(false)}>
          {busy === 'check' ? t('Checking…') : t('Check now')}
        </button>
        <button className="btn primary" disabled={busy !== '' || !enabled} onClick={() => void run(true)}>
          {busy === 'run' ? t('Running…') : t('Sync now')}
        </button>
        {dirty && <span className="dialog-hint">{t('Unsaved changes are saved first.')}</span>}
      </div>
      <p className="dialog-hint settings-hint">
        {t('“Check now” shows what would change and changes nothing. “Sync now” applies it, even past the safety stop.')}
      </p>
      {runErr && <div className="login-error">{runErr}</div>}
      {result && (
        <div className="pa-card group-sync-result">
          <strong>{result.applied ? t('Done') : t('This is what would change')}</strong>
          {result.held && (
            <p className="dialog-hint settings-hint pa-warn">
              {plural(
                result.losing,
                'This takes access away from {n} person at once, so the automatic run holds it back. Look through the list, then press “Sync now”.',
                'This takes access away from {n} people at once, so the automatic run holds it back. Look through the list, then press “Sync now”.',
              )}
            </p>
          )}
          {result.changes.length === 0 ? (
            <span className="dialog-hint">{t('Nothing to change.')}</span>
          ) : (
            <ul className="group-sync-changes">
              {result.changes.map((c, i) => (
                <li key={i} className={'group-sync-' + c.kind}>
                  {describeChange(c)}
                </li>
              ))}
            </ul>
          )}
        </div>
      )}

      <label>{t('Last run')}</label>
      <p className="dialog-hint settings-hint">
        {!state.at
          ? t('Not run yet.')
          : state.code
            ? `${formatMoment(state.at)} · ${serverMessage(state.code, state.error ?? '', { detail: state.detail ?? '' })}`
            : state.held
              ? `${formatMoment(state.at)} · ${plural(state.losing, 'held back, {n} person would lose access', 'held back, {n} people would lose access')}`
              : `${formatMoment(state.at)} · ${countLine || t('nothing to change')}`}
      </p>

      {cfg.revoked.length > 0 && (
        <>
          <h3>{t('Taken away by hand')}</h3>
          <p className="dialog-hint settings-hint">
            {t('A group would give these, but somebody took them away by hand. They stay away until you hand them back to the group.')}
          </p>
          {cfg.revoked.map((x) => (
            <div key={x.workspaceId + x.userId} className="hook-row">
              <div className="hook-row-main">
                <span>
                  {x.userName} · {x.workspaceName}
                </span>
                <span className="dialog-hint">{formatMoment(x.revokedAt)}</span>
              </div>
              <button
                className="btn-sm"
                onClick={() => {
                  void api
                    .liftGroupRevocation(x.workspaceId, x.userId)
                    .then(adopt)
                    .catch((e) => toast((e as Error).message));
                }}
              >
                {t('Hand back to the group')}
              </button>
            </div>
          ))}
        </>
      )}
    </>
  );
}
