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

// formatEventTime labels a calendar event. Timed events use the browser's
// timezone. All-day events are plain calendar dates, so they are read from the
// date part and never shifted by a timezone conversion.
export function formatEventTime(event, now = new Date(), locale = []) {
  const text = String(event?.start || '');
  const allDay = Boolean(event?.allDay);
  const [year, month, day] = text.slice(0, 10).split('-').map(Number);
  const start = allDay ? new Date(year, month - 1, day) : new Date(text);
  if (!text || Number.isNaN(start.getTime())) return '';

  // A weekday alone is only unambiguous for the coming week.
  const midnight = (date) => Date.UTC(date.getFullYear(), date.getMonth(), date.getDate());
  const daysAway = (midnight(start) - midnight(now)) / 86400000;
  const options = { weekday: 'short' };
  if (daysAway < 0 || daysAway > 6) Object.assign(options, { day: 'numeric', month: 'short' });
  if (allDay) return `${start.toLocaleDateString(locale, options)} · all day`;
  return start.toLocaleString(locale, { ...options, hour: '2-digit', minute: '2-digit' });
}

// parsePrometheusQueries reads "label|PromQL query|unit" lines. PromQL only
// contains "|" inside quoted strings, so a pipe outside quotes starts the unit.
export function parsePrometheusQueries(text) {
  return String(text || '').split('\n').map((line) => {
    const labelEnd = line.indexOf('|');
    if (labelEnd < 0) return { label: line.trim(), query: '', unit: '' };
    const rest = line.slice(labelEnd + 1);
    let quote = '';
    let unitStart = -1;
    for (let index = 0; index < rest.length; index += 1) {
      const char = rest[index];
      if (quote) {
        if (char === '\\' && quote !== '`') index += 1;
        else if (char === quote) quote = '';
      } else if (char === '"' || char === "'" || char === '`') {
        quote = char;
      } else if (char === '|') {
        unitStart = index;
        break;
      }
    }
    return {
      label: line.slice(0, labelEnd).trim(),
      query: (unitStart < 0 ? rest : rest.slice(0, unitStart)).trim(),
      unit: unitStart < 0 ? '' : rest.slice(unitStart + 1).trim(),
    };
  }).filter((query) => query.label && query.query);
}

// resolveThemeVariables layers themes from general to specific. A preset chosen
// by a board therefore also wins over colours customised in the global theme.
export function resolveThemeVariables(presets, globalTheme, boardTheme) {
  const preset = (name) => presets[name] || presets.blackflame;
  return {
    ...preset(globalTheme?.preset),
    ...(globalTheme?.variables || {}),
    ...(boardTheme?.preset ? preset(boardTheme.preset) : {}),
    ...(boardTheme?.variables || {}),
  };
}

// themeOverrides keeps only the variables that differ from the preset, so a
// saved theme does not pin every colour of the preset it was based on.
export function themeOverrides(preset, variables) {
  return Object.fromEntries(Object.entries(variables || {})
    .filter(([key, value]) => preset?.[key] !== value));
}

// dashboardChanged reports whether two bootstrap responses would render a
// different dashboard. Status and discovery timestamps are not compared.
export function dashboardChanged(previous, next) {
  const relevant = (boot) => JSON.stringify([
    boot?.config, boot?.configError || '', Boolean(boot?.authenticated),
    Boolean(boot?.setupRequired), Boolean(boot?.readOnly), Boolean(boot?.editable),
  ]);
  return relevant(previous) !== relevant(next);
}

// findIcons picks the icons the picker shows. Without a query that is the
// user's uploads and the popular icons; a query searches everything, best
// matches first. total counts all matches, including those over the limit.
export function findIcons(list, query, limit = 96) {
  const uploads = list?.uploads || [];
  const popular = list?.popular || [];
  const needle = String(query || '').trim().toLowerCase().replace(/\s+/g, '-');
  if (!needle) {
    const names = [...new Set([...uploads, ...popular])];
    return { names, total: names.length };
  }
  const rank = (name) => {
    if (name === needle) return 0;
    if (name.startsWith(needle)) return 1;
    return name.includes(`-${needle}`) ? 2 : 3;
  };
  const matches = [...new Set([...uploads, ...popular, ...(list?.catalog || [])])]
    .filter((name) => name.toLowerCase().includes(needle))
    .sort((a, b) => rank(a) - rank(b) || a.localeCompare(b));
  return { names: matches.slice(0, limit), total: matches.length };
}
