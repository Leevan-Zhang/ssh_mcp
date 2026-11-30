/* SMS 控制台前端脚本：表格过滤 + 一键复制 */
(function () {
  "use strict";

  /* 表格客户端过滤：input[data-filter-table] → 对应 tbody 行显隐 */
  document.querySelectorAll("[data-filter-table]").forEach(function (input) {
    var table = document.querySelector(input.getAttribute("data-filter-table"));
    if (!table) return;
    input.addEventListener("input", function () {
      var q = input.value.trim().toLowerCase();
      table.querySelectorAll("tbody tr").forEach(function (tr) {
        tr.style.display = tr.innerText.toLowerCase().indexOf(q) >= 0 ? "" : "none";
      });
    });
  });

  /* 一键复制：button[data-copy="文本"] 或 button[data-copy-target="#id"] */
  function flashCopied(btn) {
    var old = btn.textContent;
    btn.classList.add("copied");
    btn.textContent = "已复制";
    setTimeout(function () {
      btn.classList.remove("copied");
      btn.textContent = old;
    }, 1600);
  }
  function copyText(text, btn) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () { flashCopied(btn); }, function () { fallbackCopy(text, btn); });
    } else {
      fallbackCopy(text, btn);
    }
  }
  function fallbackCopy(text, btn) {
    var ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    try { document.execCommand("copy"); } catch (e) { /* 忽略 */ }
    document.body.removeChild(ta);
    flashCopied(btn);
  }
  document.querySelectorAll("[data-copy]").forEach(function (btn) {
    btn.addEventListener("click", function () { copyText(btn.getAttribute("data-copy"), btn); });
  });
  document.querySelectorAll("[data-copy-target]").forEach(function (btn) {
    btn.addEventListener("click", function () {
      var el = document.querySelector(btn.getAttribute("data-copy-target"));
      if (el) copyText(el.textContent, btn);
    });
  });
})();
