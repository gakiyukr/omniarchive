// 主題防閃爍腳本：抽離為外部同源靜態檔，遵守嚴格 CSP (script-src 'self') 並避免 Console 違規報錯。
(function () {
  var saved = localStorage.getItem("tgarch_theme");
  var theme =
    saved === "dark" || saved === "light"
      ? saved
      : window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches
        ? "dark"
        : "light";
  document.documentElement.classList.add(theme);
  document.documentElement.setAttribute("data-theme", theme);
})();
