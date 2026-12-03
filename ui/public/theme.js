// Runs before the stylesheet so the chosen theme applies on first paint.
// Order: ?mode=light|dark, then the saved choice, then the system scheme.
(() => {
  let mode = null;
  try {
    const q = new URLSearchParams(location.search).get('mode');
    if (q === 'light' || q === 'dark') mode = q;
    if (!mode) {
      const saved = localStorage.getItem('proba-theme');
      if (saved === 'light' || saved === 'dark') mode = saved;
    }
  } catch {
    mode = null;
  }
  if (!mode) {
    mode = typeof matchMedia === 'function' && matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  }
  document.documentElement.dataset.theme = mode;
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute('content', mode === 'dark' ? '#0B0C0F' : '#F7F7F5');
})();
