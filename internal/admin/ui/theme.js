// Runs before the page paints, so a saved theme never flashes the wrong
// colours. Kept in its own file because the page's CSP forbids inline scripts.
// "system" (or nothing saved) means: follow the operating system.
try {
  const t = localStorage.getItem("unilb-theme");
  if (t === "light" || t === "dark") document.documentElement.dataset.theme = t;
} catch { /* storage blocked: follow the system */ }
