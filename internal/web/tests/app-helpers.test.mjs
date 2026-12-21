import assert from 'node:assert/strict';
import test from 'node:test';

import { esc, reorderItems, safeURL } from '../dist/app-helpers.js';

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
