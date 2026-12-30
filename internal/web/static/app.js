// 画面の補助。ここが動かなくても、投稿・検索・閲覧はすべて使える。
(() => {
  'use strict';

  const copyText = async (text) => {
    if (navigator.clipboard && window.isSecureContext) return navigator.clipboard.writeText(text);
    const t = document.createElement('textarea');
    t.value = text;
    t.className = 'vh';
    document.body.append(t);
    t.select();
    const ok = document.execCommand('copy');
    t.remove();
    if (!ok) throw new Error('copy failed');
  };

  document.addEventListener('click', async (e) => {
    const b = e.target.closest('button');
    if (!b) return;
    if (b.dataset.copy) {
      const label = b.dataset.label || (b.dataset.label = b.textContent);
      try {
        await copyText(document.getElementById(b.dataset.copy).textContent.trim() + (b.dataset.copy === 'cite-bib' ? '\n' : ''));
        b.textContent = 'コピーしました';
      } catch {
        b.textContent = 'コピーできませんでした';
      }
      setTimeout(() => { b.textContent = label; }, 1800);
    } else if ('remove' in b.dataset) {
      b.closest('[data-row]').remove();
    } else if ('up' in b.dataset) {
      const row = b.closest('[data-row]');
      if (row.previousElementSibling) row.previousElementSibling.before(row);
      b.focus();
    }
  });

  const showRowTools = (root) => root.querySelectorAll('[data-up],[data-remove]').forEach((b) => { b.hidden = false; });
  showRowTools(document);
  document.addEventListener('htmx:afterSettle', (e) => {
    showRowTools(document);
    if (e.target.id === 'authors') e.target.lastElementChild?.querySelector('input')?.focus();
  });

  document.addEventListener('submit', (e) => {
    const f = e.target;
    if (f.dataset.confirm && !window.confirm(f.dataset.confirm)) { e.preventDefault(); return; }
    if (!f.dataset.maxMb) return;
    const file = f.elements.pdf.files[0];
    const note = f.querySelector('[data-progress]');
    if (file && file.size > Number(f.dataset.maxMb) * 1024 * 1024) {
      e.preventDefault();
      note.textContent = `PDFは${f.dataset.maxMb}MB以内にしてください（選んだファイルは${Math.ceil(file.size / 1048576)}MB）。`;
      f.elements.pdf.focus();
      return;
    }
    note.textContent = file ? 'アップロードしています…' : '保存しています…';
  });
})();
