// Run before stylesheets so the saved or system theme applies on first paint.
(() => {
  let saved;
  try {
    saved = localStorage.getItem('faber-theme');
  } catch {
    /* Use the system scheme. */
  }
  const explicit = saved === 'light' || saved === 'dark';
  if (explicit) {
    document.documentElement.dataset.theme = saved;
  } else {
    delete document.documentElement.dataset.theme;
  }
  const dark = explicit
    ? saved === 'dark'
    : typeof matchMedia === 'function' && matchMedia('(prefers-color-scheme: dark)').matches;
  const schemeMeta = document.querySelector('meta[name="color-scheme"]');
  if (schemeMeta) schemeMeta.setAttribute('content', dark ? 'dark' : 'light');
  const colorMeta = document.querySelector('meta[name="theme-color"]');
  if (colorMeta) colorMeta.setAttribute('content', dark ? '#0B0C0F' : '#F5F6F8');
})();
