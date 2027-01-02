import assert from 'node:assert/strict';
import test from 'node:test';

import {
  dashboardChanged, esc, findIcons, formatEventTime, parsePrometheusQueries,
  reorderItems, resolveThemeVariables, safeURL, themeOverrides,
} from '../dist/app-helpers.js';

test('esc escapes HTML metacharacters', () => {
  assert.equal(esc(`<img src="x" onerror='alert(1)'>&`), '&lt;img src=&quot;x&quot; onerror=&#39;alert(1)&#39;&gt;&amp;');
  assert.equal(esc(null), '');
  assert.equal(esc(undefined), '');
  assert.equal(esc(42), '42');
});

test('safeURL allows only http and https', () => {
  const origin = 'https://dash.example';
  assert.equal(safeURL('https://example.com/path?q=1', origin), 'https://example.com/path?q=1');
  assert.equal(safeURL('http://example.com', origin), 'http://example.com/');
  assert.equal(safeURL('/relative', origin), 'https://dash.example/relative');
  for (const value of ['javascript:alert(1)', 'data:text/html,hi', 'file:///etc/passwd', 'ftp://example.com', '']) {
    if (value === '') {
      assert.equal(safeURL(value, origin), 'https://dash.example/');
    } else {
      assert.equal(safeURL(value, origin), '#', value);
    }
  }
});

test('reorderItems moves tiles by original target index', () => {
  const items = [{ id: 1 }, { id: 2 }, { id: 3 }];
  assert.deepEqual(reorderItems(items, 1, 2).map((item) => item.id), [2, 1, 3]);
  assert.deepEqual(reorderItems(items, 1, 3).map((item) => item.id), [2, 3, 1]);
  assert.deepEqual(reorderItems(items, 3, 1).map((item) => item.id), [3, 1, 2]);
  assert.deepEqual(reorderItems(items, 3, 2).map((item) => item.id), [1, 3, 2]);
  assert.deepEqual(reorderItems(items, 2, 2).map((item) => item.id), [1, 2, 3]);
  assert.deepEqual(reorderItems(items, 1, null).map((item) => item.id), [2, 3, 1]);
  assert.deepEqual(reorderItems(items, 3, null).map((item) => item.id), [1, 2, 3]);
  assert.deepEqual(reorderItems(items, 1, 999).map((item) => item.id), [2, 3, 1]);
  assert.deepEqual(reorderItems(items, 999, 2).map((item) => item.id), [1, 2, 3]);
  assert.deepEqual(items.map((item) => item.id), [1, 2, 3], 'input array must not be mutated');
});

test('formatEventTime never shifts all-day events between timezones', () => {
  const previous = process.env.TZ;
  try {
    for (const zone of ['UTC', 'Europe/Warsaw', 'America/New_York', 'Pacific/Auckland']) {
      process.env.TZ = zone;
      const now = new Date(2026, 11, 23, 12);
      for (const start of ['2026-12-24T00:00:00Z', '2026-12-24T00:00:00+01:00', '2026-12-24T00:00:00-05:00']) {
        assert.equal(formatEventTime({ start, allDay: true }, now, 'en-GB'), 'Thu · all day', `${zone} ${start}`);
      }
    }
  } finally {
    if (previous === undefined) delete process.env.TZ;
    else process.env.TZ = previous;
  }
});

test('formatEventTime adds the date when a weekday alone is ambiguous', () => {
  const now = new Date(2026, 11, 23, 12);
  const label = (month, day) => formatEventTime({ start: new Date(2026, month, day, 9).toISOString() }, now, 'en-GB');
  assert.equal(label(11, 23), 'Wed 09:00');
  assert.equal(label(11, 29), 'Tue 09:00');
  assert.match(label(11, 30), /Wed.*30 Dec.*09:00/);
  assert.match(label(11, 22), /Tue.*22 Dec.*09:00/, 'events that already started show their date');
  assert.equal(formatEventTime({}), '');
  assert.equal(formatEventTime({ start: 'nonsense' }), '');
});

test('parsePrometheusQueries keeps pipes inside quoted strings', () => {
  assert.deepEqual(parsePrometheusQueries([
    'Up|up{job=~"node|smart"}',
    'Up unit | up{job=~"node|smart"} | count',
    "Single|up{job=~'a|b'}|x",
    'Escaped|up{job=~"a\\"|b"}|x',
    'Plain|up',
    'Trailing|up|',
    '',
    'no query',
    '|up',
  ].join('\n')), [
    { label: 'Up', query: 'up{job=~"node|smart"}', unit: '' },
    { label: 'Up unit', query: 'up{job=~"node|smart"}', unit: 'count' },
    { label: 'Single', query: "up{job=~'a|b'}", unit: 'x' },
    { label: 'Escaped', query: 'up{job=~"a\\"|b"}', unit: 'x' },
    { label: 'Plain', query: 'up', unit: '' },
    { label: 'Trailing', query: 'up', unit: '' },
  ]);
  assert.deepEqual(parsePrometheusQueries(undefined), []);
});

test('theme layers let a board preset win over global colours', () => {
  const presets = {
    blackflame: { bg: 'black', accent: 'orange' },
    light: { bg: 'white', accent: 'red' },
  };
  const global = { preset: 'blackflame', variables: { bg: 'navy', tileSize: '200px' } };
  assert.deepEqual(resolveThemeVariables(presets, global, {}), { bg: 'navy', accent: 'orange', tileSize: '200px' });
  assert.deepEqual(
    resolveThemeVariables(presets, global, { preset: 'light', variables: { accent: 'blue' } }),
    { bg: 'white', accent: 'blue', tileSize: '200px' },
  );
  assert.deepEqual(resolveThemeVariables(presets, { preset: 'unknown' }, undefined), presets.blackflame);
  assert.deepEqual(themeOverrides(presets.light, { bg: 'white', accent: 'blue', font: 'serif' }), { accent: 'blue', font: 'serif' });
});

test('dashboardChanged ignores status and discovery timestamps', () => {
  const boot = { config: { boards: [{ slug: 'home' }] }, authenticated: true, status: {}, discovery: { lastSync: 1 } };
  assert.equal(dashboardChanged(boot, { ...boot, status: { a: 1 }, discovery: { lastSync: 2 }, csrf: 'new' }), false);
  assert.equal(dashboardChanged(boot, { ...boot, config: { boards: [] } }), true);
  assert.equal(dashboardChanged(boot, { ...boot, authenticated: false }), true);
  assert.equal(dashboardChanged(boot, { ...boot, configError: 'invalid' }), true);
});

test('findIcons shows uploads and popular icons until there is a query', () => {
  const list = {
    uploads: ['custom-1'],
    popular: ['plex', 'home-assistant'],
    catalog: ['airplex', 'home-assistant', 'home-assistant-light', 'mailhog', 'my-plex', 'plex', 'plex-light'],
  };
  assert.deepEqual(findIcons(list, ''), { names: ['custom-1', 'plex', 'home-assistant'], total: 3 });
  assert.deepEqual(findIcons(list, 'plex').names, ['plex', 'plex-light', 'my-plex', 'airplex']);
  assert.deepEqual(findIcons(list, ' Home Assistant ').names, ['home-assistant', 'home-assistant-light']);
  assert.deepEqual(findIcons(list, 'plex', 2), { names: ['plex', 'plex-light'], total: 4 });
  assert.deepEqual(findIcons(list, 'custom').names, ['custom-1']);
  assert.deepEqual(findIcons(list, 'nothing'), { names: [], total: 0 });
  assert.deepEqual(findIcons(null, 'plex'), { names: [], total: 0 });
});
