(() => {
  const key = 'tunedav-theme';
  const modes = ['system', 'light', 'dark'];
  const names = {system:'跟随系统', light:'浅色', dark:'深色'};
  const system = matchMedia('(prefers-color-scheme: dark)');
  const root = document.documentElement;
  let preference = 'system';

  function readPreference() {
    try {
      const value = localStorage.getItem(key);
      return modes.includes(value) ? value : 'system';
    } catch { return 'system'; }
  }

  function apply() {
    root.dataset.theme = preference === 'system' ? (system.matches ? 'dark' : 'light') : preference;
    document.querySelectorAll('[data-theme-toggle]').forEach(button => {
      const next = modes[(modes.indexOf(preference) + 1) % modes.length];
      const label = `主题：${names[preference]}，点击切换为${names[next]}`;
      button.setAttribute('aria-label', label);
      button.title = label;
      button.querySelector('use').setAttribute('href', `#icon-${preference === 'system' ? 'monitor' : preference === 'light' ? 'sun' : 'moon'}`);
    });
    document.querySelectorAll('[data-theme-select]').forEach(select => { select.value = preference });
  }

  function setPreference(value) {
    if(!modes.includes(value)) return;
    preference = value;
    try { localStorage.setItem(key, preference); } catch {}
    apply();
  }

  preference = readPreference();
  apply();
  system.addEventListener('change', () => { if(preference === 'system') apply() });
  window.addEventListener('storage', event => {
    if(event.key === key || event.key === null) { preference = readPreference(); apply() }
  });
  document.addEventListener('DOMContentLoaded', () => {
    apply();
    document.querySelectorAll('[data-theme-toggle]').forEach(button => button.addEventListener('click', () => {
      setPreference(modes[(modes.indexOf(preference) + 1) % modes.length]);
    }));
    document.querySelectorAll('[data-theme-select]').forEach(select => select.addEventListener('change', () => setPreference(select.value)));
    requestAnimationFrame(() => requestAnimationFrame(() => { root.classList.add('theme-ready') }));
  });
})();
