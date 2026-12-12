import assert from 'node:assert/strict';
import { eventually, withFixture } from './fixture.mjs';

// A due date with a time of day: the follow-up on a lead is a call at 14:30,
// not just "the 14th". With Include time on, a date property offers a time
// field beside the day in the table and the form, the calendar view writes the
// time ahead of the title and orders a day by it, and the subscription link
// carries the zone the time is meant in, so Outlook (which reads a time
// without a zone as UTC) shows the call at 14:30 and not an hour later.
await withFixture(async ({ page, context, api, base, path, open }) => {
  page.setDefaultTimeout(15000);
  const collectionId = path.split('/').pop();
  // Today on this machine's clock, which is the browser's too: the calendar
  // view opens on the current month and the rows have to be in it.
  const now = new Date();
  const pad = (n) => String(n).padStart(2, '0');
  const today = `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
  await api('PUT', path, {
    schema: [{ id: 'due', name: 'Due', type: 'date', dateTime: true }],
    views: [
      { id: 'table', name: 'Table', type: 'table' },
      { id: 'cal', name: 'Calendar', type: 'calendar', dateProp: 'due' },
      { id: 'form', name: 'Form', type: 'form' },
    ],
  });
  const ids = {};
  for (const [title, due] of [
    ['Call Acme', `${today}T14:30`],
    ['Write to Northwind', today],
    ['Visit Globex', `${today}T09:00`],
  ]) {
    ids[title] = (await api('POST', '/api/pages', { parentId: collectionId, title, props: { due } })).id;
  }
  const due = async (title) => (await api('GET', `/api/pages/${ids[title]}`)).props.due;

  await page.goto(`${base}/p/${collectionId}`);
  const rows = page.locator('.collection-scroll .db-table tbody tr');
  // Three of our own plus the fixture's two, which carry no date.
  await eventually(async () => (await rows.count()) === 5);
  const row = (title) => rows.filter({ hasText: title });
  const timeIn = (title) => row(title).locator('input[type="time"]');

  // The time stored is the time shown, and the all-day row offers an empty one.
  assert.equal(await timeIn('Call Acme').inputValue(), '14:30');
  assert.equal(await timeIn('Write to Northwind').inputValue(), '');

  // Giving the all-day row a time stores day and time together...
  await timeIn('Write to Northwind').fill('10:15');
  await eventually(async () => (await due('Write to Northwind')) === `${today}T10:15`);
  // ...and emptying it makes it all-day again, the day untouched.
  await timeIn('Write to Northwind').fill('');
  await eventually(async () => (await due('Write to Northwind')) === today);

  // Switched off, the field goes where there is no time, and stays where there
  // is one, so a time that came from an agent can still be changed or removed.
  const includeTime = () => page.getByRole('checkbox', { name: 'Include time' });
  await open();
  assert.equal(await includeTime().isChecked(), true);
  await includeTime().uncheck();
  await page.getByRole('button', { name: 'Save', exact: true }).click();
  await eventually(async () => {
    const schema = (await api('GET', path)).schema;
    return schema.find((p) => p.id === 'due')?.dateTime === undefined;
  });
  await eventually(async () => (await row('Write to Northwind').locator('input[type="time"]').count()) === 0);
  assert.equal(await row('Call Acme').locator('input[type="time"]').count(), 1);
  assert.equal(await due('Call Acme'), `${today}T14:30`, 'switching the setting changes no stored value');
  await open();
  await includeTime().check();
  await page.getByRole('button', { name: 'Save', exact: true }).click();
  await eventually(async () => (await api('GET', path)).schema.find((p) => p.id === 'due')?.dateTime === true);
  await eventually(async () => (await row('Write to Northwind').locator('input[type="time"]').count()) === 1);

  // The calendar: what has no time first, then by the clock, the time ahead of
  // the title.
  await page.locator('.view-tab', { hasText: 'Calendar' }).click();
  const events = page.locator('.calendar-event');
  await eventually(async () => (await events.count()) === 3);
  const texts = await events.allInnerTexts();
  assert.match(texts[0], /Write to Northwind/);
  assert.match(texts[1], /9:00.*Visit Globex/s);
  assert.match(texts[2], /2:30.*Call Acme/s);
  assert.equal(await events.nth(0).locator('.cal-event-time').count(), 0, 'an all-day entry shows no time');

  // The form offers the time too, and what it creates carries it.
  await page.locator('.view-tab', { hasText: 'Form' }).click();
  await page.getByPlaceholder('Name of the entry').fill('Call Initech');
  const field = page.locator('.form-field', { hasText: 'Due' });
  await field.locator('input[type="date"]').fill(today);
  await field.locator('input[type="time"]').fill('16:45');
  await page.locator('.form-submit').click();
  await eventually(async () => {
    const list = await api('GET', `/api/collections/${collectionId}/rows`);
    return (list.rows ?? list).some((r) => r.title === 'Call Initech' && r.props?.due === `${today}T16:45`);
  });

  // The subscription link names the zone, and the feed writes the call as the
  // instant 14:30 names on this clock.
  await page.locator('.user-menu-btn').click();
  await page.getByRole('button', { name: 'Subscribe to calendar' }).click();
  const link = page.locator('.invite-input');
  await eventually(async () => (await link.inputValue()).startsWith('webcal://'));
  const webcal = await link.inputValue();
  assert.match(webcal, /[?&]tz=[A-Za-z]/, 'the link carries the zone');
  await page.getByText('Outlook on the web can take several hours').waitFor();
  const feed = await (await context.request.get(webcal.replace(/^webcal:/, 'http:'))).text();
  const event = feed.split('BEGIN:VEVENT').find((b) => b.includes('SUMMARY:Call Acme ('));
  assert(event, 'the feed holds the call');
  const want = await page.evaluate((day) => new Date(`${day}T14:30`).toISOString(), today);
  const stamp = want.replace(/[-:]/g, '').replace(/\.\d+Z$/, 'Z');
  assert(event.includes(`DTSTART:${stamp}\r\n`), `want DTSTART:${stamp} in\n${event}`);
  assert(event.includes(`/p/${ids['Call Acme']}`), 'the event links to its row');
  const allDay = feed.split('BEGIN:VEVENT').find((b) => b.includes('SUMMARY:Write to Northwind ('));
  assert(allDay.includes(`DTSTART;VALUE=DATE:${today.replace(/-/g, '')}\r\n`), 'a day without a time stays all-day');
});
console.log('date-time: ok');
