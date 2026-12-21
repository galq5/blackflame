export function esc(value) {
  return String(value ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;');
}

export function safeURL(value, origin = globalThis.location?.origin || '') {
  try {
    const parsed = new URL(String(value || ''), origin);
    return parsed.protocol === 'http:' || parsed.protocol === 'https:' ? parsed.href : '#';
  } catch {
    return '#';
  }
}

export function reorderItems(items, draggedId, targetId = null) {
  const next = Array.isArray(items) ? [...items] : [];
  const from = next.findIndex((item) => item.id === draggedId);
  if (from < 0) return next;
  let to = targetId === null || targetId === undefined
    ? next.length
    : next.findIndex((item) => item.id === targetId);
  if (to < 0) to = next.length;
  const [moved] = next.splice(from, 1);
  next.splice(to, 0, moved);
  return next;
}
