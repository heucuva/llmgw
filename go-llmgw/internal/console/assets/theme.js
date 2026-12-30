(() => {
  const system = matchMedia('(prefers-color-scheme: dark)');
  const key = 'llmgw.theme';
  const root = document.documentElement;
  const preferred = () => system.matches ? 'dark' : 'light';
  let override;
  try { override = localStorage.getItem(key); } catch {}

  function apply() {
    const mode = override === 'dark' || override === 'light' ? override : 'system';
    root.dataset.theme = mode === 'system' ? preferred() : mode;
    const selector = document.getElementById('theme');
    if (!selector) return;
    selector.querySelector(`input[value="${mode}"]`).checked = true;
    window.dispatchEvent(new Event('themechange'));
  }

  apply();
  system.addEventListener('change', apply);
  window.addEventListener('storage', event => {
    if (event.key !== key && event.key !== null) return;
    override = event.newValue;
    apply();
  });
  document.addEventListener('DOMContentLoaded', () => {
    apply();
    document.getElementById('theme').addEventListener('change', event => {
      override = event.target.value === 'system' ? null : event.target.value;
      apply();
      try {
        if (override) localStorage.setItem(key, override);
        else localStorage.removeItem(key);
      } catch {}
    });
  });
})();