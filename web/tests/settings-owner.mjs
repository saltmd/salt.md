import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { withFixture } from './fixture.mjs';

// The instance settings are the owner's (ownerOnly in server.go). An admin who
// is not the owner opens the same dialog to read it: every control off, the
// mailbox links gone, no Save, and one sentence that says why. The owner's
// dialog stays as it was.
await withFixture(async ({ page, context, api, base }) => {
  page.setDefaultTimeout(12000);
  const errors = [];
  page.on('pageerror', (e) => errors.push(e.message));
  const notice = 'Only the owner of this instance can change these settings. You see them as they are.';

  const openSettings = async (p) => {
    await p.goto(base + '/');
    await p.locator('.user-menu-btn').click();
    await p.locator('.menu').getByText('Instance settings', { exact: true }).click();
    const dialog = p.getByRole('dialog', { name: 'Instance settings' });
    await dialog.locator('.settings-tabs').waitFor();
    return dialog;
  };
  const tab = (dialog, name) => dialog.locator('.settings-tabs').getByRole('button', { name, exact: true }).click();

  const password = randomUUID();
  await api('POST', '/api/users', { name: 'Second Admin', email: 'second-admin@example.test', password, isAdmin: true });
  const other = await context.browser().newContext({ viewport: { width: 1200, height: 900 }, locale: 'en-US' });
  try {
    const login = await other.request.post(base + '/api/login', { data: { email: 'second-admin@example.test', password } });
    assert(login.ok(), await login.text());
    const p = await other.newPage();
    p.on('pageerror', (e) => errors.push(e.message));
    const dialog = await openSettings(p);

    await dialog.getByText(notice, { exact: true }).waitFor();
    assert.equal(await dialog.getByRole('button', { name: 'Save', exact: true }).count(), 0, 'no Save for an admin');
    await dialog.getByRole('button', { name: 'Close', exact: true }).waitFor();
    assert(await dialog.getByPlaceholder('e.g. Acme Notes').isDisabled(), 'the instance name is greyed out');

    await tab(dialog, 'Access');
    assert(await dialog.getByPlaceholder('00000000-0000-…').isDisabled(), 'the Microsoft app is greyed out');
    assert(await dialog.locator('select').first().isDisabled(), 'who may register is greyed out');

    await tab(dialog, 'Email');
    assert.equal(await dialog.getByText('Connect with Microsoft', { exact: true }).count(), 0, 'no link to connect a mailbox');
    assert(await dialog.getByRole('button', { name: 'Send test mail', exact: true }).isDisabled());

    await tab(dialog, 'Webhooks');
    assert(await dialog.getByPlaceholder('https://hooks.example.com/salt').isDisabled());

    await tab(dialog, 'Maintenance');
    assert(await dialog.getByRole('button', { name: 'Download backup (.tar.gz)', exact: true }).isDisabled());

    // The tabs themselves still switch: reading is the point.
    assert.equal(await dialog.locator('.settings-tabs .view-tab.active').innerText(), 'Maintenance');
    await dialog.getByRole('button', { name: 'Close', exact: true }).click();
    await dialog.waitFor({ state: 'detached' });
  } finally {
    await other.close();
  }

  // The owner: the same dialog, everything live.
  const dialog = await openSettings(page);
  assert.equal(await dialog.getByText(notice, { exact: true }).count(), 0);
  assert(await dialog.getByPlaceholder('e.g. Acme Notes').isEnabled());
  await dialog.getByPlaceholder('e.g. Acme Notes').fill('Acme Notes');
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await dialog.waitFor({ state: 'detached' });
  assert.equal((await api('GET', '/api/settings')).instanceName, 'Acme Notes');

  // The two new sign-in refusals arrive as codes and read as sentences.
  for (const [code, text] of [
    ['oauth_linked_elsewhere', 'This account is linked to a Microsoft account of another organisation. Sign in with that one, or ask the owner of this instance.'],
    ['oauth_ms_email_unverified', 'Microsoft does not confirm this address for your account, so it cannot sign you in here.'],
  ]) {
    const anon = await context.browser().newContext({ locale: 'en-US' });
    try {
      const q = await anon.newPage();
      await q.goto(`${base}/?oauthError=${code}`);
      await q.getByText(text, { exact: false }).waitFor();
    } finally {
      await anon.close();
    }
  }

  assert.deepEqual(errors, []);
  console.log('settings-owner: ok');
});
