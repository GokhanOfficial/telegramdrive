// Applies the saved theme before first paint (kept external for the CSP).
try {
  var t = localStorage.getItem("tgd.theme");
  if (t === "light" || t === "dark") document.documentElement.dataset.theme = t;
} catch (e) {
  /* storage unavailable */
}
