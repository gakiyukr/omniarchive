// 主題防閃爍腳本：支援 system / light / dark 三態偏好，遵守嚴格 CSP (script-src 'self')。
(function () {
  var pref = localStorage.getItem("tgarch_theme") || "system";
  var resolved =
    pref === "dark" || pref === "light"
      ? pref
      : window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches
        ? "dark"
        : "light";
  document.documentElement.classList.add(resolved);
  document.documentElement.setAttribute("data-theme", resolved);
})();
