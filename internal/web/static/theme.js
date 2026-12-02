// The theme is set before the page is drawn, so that a dark page does not
// flash white first. Loaded in <head> without defer for that; app.js has the
// switch. A file of its own rather than inline: the content policy allows
// this site's script files only.
(function () {
  var t = null;
  try { t = localStorage.getItem('theme'); } catch (e) {}
  if (t !== 'light' && t !== 'dark') t = matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  document.documentElement.dataset.theme = t;
})();
