// locale — small progressive enhancements. Every page works without this file;
// it adds the theme switch, local times, confirmations and the editor comforts.
(function () {
  'use strict';

  var $ = function (sel, root) { return (root || document).querySelector(sel); };
  var $$ = function (sel, root) { return Array.prototype.slice.call((root || document).querySelectorAll(sel)); };

  // ---------- theme ----------

  var toggle = $('#theme-toggle');
  if (toggle) {
    toggle.addEventListener('click', function () {
      var next = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
      document.documentElement.dataset.theme = next;
      try { localStorage.setItem('theme', next); } catch (e) {}
    });
  }
  // follow the system while the user has not chosen explicitly
  matchMedia('(prefers-color-scheme: dark)').addEventListener('change', function (e) {
    var stored = null;
    try { stored = localStorage.getItem('theme'); } catch (err) {}
    if (!stored) document.documentElement.dataset.theme = e.matches ? 'dark' : 'light';
  });

  // ---------- generic helpers ----------

  // timestamps are rendered in UTC by the server; show them in local time
  function localTimes() {
    $$('time[data-local]').forEach(function (t) {
      var d = new Date(t.getAttribute('datetime'));
      var dateOnly = t.dataset.local === 'date';
      t.removeAttribute('data-local'); // done: a later pass must not touch it again
      if (isNaN(d)) return;
      t.title = t.textContent;
      t.textContent = dateOnly
        ? d.toLocaleDateString('ru', { year: 'numeric', month: 'short', day: 'numeric' })
        : d.toLocaleString('ru', { year: 'numeric', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
    });
  }
  localTimes();
  document.addEventListener('htmx:afterSwap', localTimes); // fragments swapped in later

  document.addEventListener('click', function (e) {
    var close = e.target.closest('.alert-close');
    if (close) close.parentNode.remove();

    // drop-down menus close on a click anywhere else, and once a choice is made
    $$('details.menu[open]').forEach(function (menu) {
      if (!menu.contains(e.target) || e.target.closest('.menu-list a, .file-actions a')) menu.open = false;
    });
  });
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape') $$('details.menu[open]').forEach(function (menu) { menu.open = false; });
  });

  document.addEventListener('submit', function (e) {
    var form = e.target;
    // the question is the form's, or that of the button the form was sent with
    var msg = (e.submitter && e.submitter.getAttribute('data-confirm')) || form.getAttribute('data-confirm');
    if (!msg) return;
    // {picked}: how many rows of the list are ticked
    msg = msg.replace('{picked}', $$('input[name=pick]').filter(function (b) { return b.checked; }).length);
    // with data-confirm-fields, {name} in the question stands for what that
    // field of the form holds: the question names the thing chosen
    if (form.hasAttribute('data-confirm-fields')) {
      msg = msg.replace(/\{(\w+)\}/g, function (all, name) {
        var field = form.elements[name];
        return field ? field.value : all;
      });
    }
    if (!confirm(msg)) e.preventDefault();
  });

  document.addEventListener('change', function (e) {
    if (e.target.matches('[data-autosubmit]') && e.target.form) e.target.form.submit();
  });

  // acting on a page of the list: "all on the page" ticks every row, and the
  // buttons say how many are ticked
  function countPicks() {
    var buttons = $$('[data-pick-count]');
    if (!buttons.length) return;
    var boxes = $$('input[name=pick]');
    var on = boxes.filter(function (b) { return b.checked; }).length;
    buttons.forEach(function (button) {
      button.textContent = button.getAttribute('data-pick-count') + ' (' + on + ')';
      button.disabled = on === 0;
    });
    var all = $('[data-pick-all]');
    if (all) {
      all.checked = on > 0 && on === boxes.length;
      all.indeterminate = on > 0 && on < boxes.length;
    }
  }
  document.addEventListener('change', function (e) {
    if (e.target.matches('[data-pick-all]')) {
      $$('input[name=pick]').forEach(function (b) { b.checked = e.target.checked; });
    }
    if (e.target.matches('[data-pick-all], input[name=pick]')) countPicks();
  });
  countPicks();
  document.addEventListener('htmx:afterSwap', countPicks); // the list is swapped in while searching

  // a choice of files in a form: data-check-all="name" ticks or unticks
  // every box of that name in its form, and the button says how many are
  // ticked. Without this script the boxes are ticked one by one, so the
  // box for all of them stays hidden.
  function countChecks(form) {
    var all = $('[data-check-all]', form);
    if (!all) return;
    var boxes = $$('input[name="' + all.getAttribute('data-check-all') + '"]', form);
    var on = boxes.filter(function (b) { return b.checked; }).length;
    all.checked = on > 0 && on === boxes.length;
    all.indeterminate = on > 0 && on < boxes.length;
    var label = $('[data-check-all-label]', form);
    if (label) label.textContent = label.getAttribute(all.checked ? 'data-on' : 'data-off');
    $$('[data-check-count]', form).forEach(function (button) {
      button.textContent = button.getAttribute('data-check-count') + (on ? ' · ' + on : '');
      button.disabled = on === 0;
    });
  }
  $$('[data-check-all]').forEach(function (all) {
    var row = all.closest('[data-check-all-row]');
    if (row) row.hidden = false;
    countChecks(all.form);
  });
  document.addEventListener('change', function (e) {
    var form = e.target.form;
    var all = form && $('[data-check-all]', form);
    if (!all) return;
    var name = all.getAttribute('data-check-all');
    if (e.target === all) {
      $$('input[name="' + name + '"]', form).forEach(function (b) { b.checked = all.checked; });
    }
    if (e.target === all || e.target.name === name) countChecks(form);
  });

  // file picker / drop zone: show what was chosen
  $$('[data-drop]').forEach(function (zone) {
    var input = $('input[type=file]', zone);
    var label = $('[data-drop-label]', zone);
    var hint = $('[data-drop-hint]', zone);
    var idle = [label.textContent, hint.textContent];
    input.addEventListener('change', function () {
      var n = input.files.length;
      if (!n) { label.textContent = idle[0]; hint.textContent = idle[1]; return; }
      label.textContent = n === 1 ? input.files[0].name : 'Выбрано файлов: ' + n;
      hint.textContent = n === 1 ? 'готов к импорту' : Array.prototype.map.call(input.files, function (f) { return f.name; }).join(', ');
    });
    ['dragenter', 'dragover'].forEach(function (ev) {
      zone.addEventListener(ev, function () { zone.classList.add('over'); });
    });
    ['dragleave', 'drop'].forEach(function (ev) {
      zone.addEventListener(ev, function () { zone.classList.remove('over'); });
    });
  });

  // A folder picked whole. Browsers do not agree on whether a file's path
  // inside the folder goes along with the file, so the paths are sent in a
  // field of their own, in the order of the files.
  document.addEventListener('submit', function (e) {
    $$('input[type=file][webkitdirectory]', e.target).forEach(function (input) {
      var name = input.name + '_paths';
      var field = $('input[type=hidden][name="' + name + '"]', e.target);
      if (!field) {
        field = document.createElement('input');
        field.type = 'hidden';
        field.name = name;
        e.target.appendChild(field);
      }
      field.value = JSON.stringify(Array.prototype.map.call(input.files, function (f) {
        return f.webkitRelativePath || f.name;
      }));
    });
  });

  // "/" focuses the search box on list pages
  document.addEventListener('keydown', function (e) {
    if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey) return;
    if (/^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement.tagName)) return;
    var search = $('input[type=search]');
    if (search) { e.preventDefault(); search.focus(); search.select(); }
  });

  // Highlight word-level differences inside [data-diff] blocks (review findings
  // in the editor and variant cards in the Duplicates tab) using DOM nodes only
  // (never innerHTML). Falls back cleanly to plain text without JS or on very
  // long lines.
  function highlightDiffs() {
    $$('[data-diff]').forEach(function (box) {
      if (box.dataset.diffDone) return;
      var curEl = $('.diff-cur', box), sugEl = $('.diff-sug', box);
      if (!curEl || !sugEl) return;
      box.dataset.diffDone = '1';
      var a = (curEl.textContent || '').split(/(\s+)/);
      var b = (sugEl.textContent || '').split(/(\s+)/);
      if (a.length * b.length > 40000) return;
      var m = a.length, n = b.length, dp = new Array(m + 1);
      for (var i = 0; i <= m; i++) {
        dp[i] = new Uint16Array(n + 1);
      }
      for (i = m - 1; i >= 0; i--) {
        for (var j = n - 1; j >= 0; j--) {
          dp[i][j] = a[i] === b[j] ? dp[i + 1][j + 1] + 1 : Math.max(dp[i + 1][j], dp[i][j + 1]);
        }
      }
      var oldFrag = document.createDocumentFragment(), newFrag = document.createDocumentFragment();
      var appendMark = function (frag, cls, s) {
        if (!s) return;
        var mark = document.createElement('mark');
        mark.className = cls;
        mark.textContent = s;
        frag.appendChild(mark);
      };
      i = 0; var j = 0;
      while (i < m && j < n) {
        if (a[i] === b[j]) {
          oldFrag.appendChild(document.createTextNode(a[i]));
          newFrag.appendChild(document.createTextNode(b[j]));
          i++; j++;
        } else if (dp[i + 1][j] >= dp[i][j + 1]) {
          appendMark(oldFrag, 'old', a[i++]);
        } else {
          appendMark(newFrag, 'new', b[j++]);
        }
      }
      while (i < m) appendMark(oldFrag, 'old', a[i++]);
      while (j < n) appendMark(newFrag, 'new', b[j++]);
      curEl.textContent = ''; curEl.appendChild(oldFrag);
      sugEl.textContent = ''; sugEl.appendChild(newFrag);
    });
  }
  highlightDiffs();
  document.addEventListener('htmx:afterSwap', highlightDiffs);

  // ---------- editor ----------

  var form = $('#editor');
  if (!form) return;

  var text = $('#text');
  var source = form.dataset.source || '';
  var qa = $('#qa');
  var counter = $('#counter');
  var initial = text.value;
  var submitting = false;

  // The checks under the field are the ones the server stores a verdict for:
  // parse() and check() mirror internal/qa/qa.go — same rules, same wording.
  // Change them together.
  var TOKEN = /\{\{|\[\[|%%|\{[^{}\n]*\}|\[(?:[^\[\]\n]|\[[^\[\]\n]*\])+\]|%\(\w+\)[#0\-+]*\d*(?:\.\d+)?[diouxXeEfFgGcrsa]|%[sdif]/g;
  // what Python's % formatting can read in a text: it formats a line before
  // Ren'Py looks for tags in it, so this is matched inside tags as well
  var PERCENT = /%%|%\(\w+\)[#0\-+]*\d*(?:\.\d+)?[diouxXeEfFgGcrsa]|%[sdif]/g;
  var SELF_CLOSING = ['w', 'p', 'nw', 'fast', 'done', 'clear', 'space', 'vspace', 'image'];
  // a line of dialogue: the game puts it through Python's % formatting, so a
  // percent sign there must be doubled or begin a placeholder of the source
  var say = form.hasAttribute('data-say');

  function bump(map, key, by) { map[key] = (map[key] || 0) + by; }
  function count(s, sub) { return s.split(sub).length - 1; }
  // what a placeholder stands for: the variable "name" for %(name)s, whatever
  // its format, and the placeholder itself for a bare %s
  function formatName(tok) { return tok[1] === '(' ? tok.slice(2, tok.indexOf(')')) : tok; }
  function tagName(tok) {
    var name = tok.slice(1, -1).trim(), closing = false;
    if (name[0] === '/') { name = name.slice(1); closing = true; }
    var cut = name.search(/[= \t]/);
    if (cut > 0) name = name.slice(0, cut);
    return { name: name, closing: closing };
  }
  function isLinkTag(tok) {
    var t = tagName(tok);
    return !t.closing && t.name === 'a';
  }
  // what an interpolation refers to: "name" for [name!t], "score" for [score:04d]
  function varName(tok) {
    var name = tok.slice(1, -1), depth = 0;
    for (var i = 0; i < name.length; i++) {
      var c = name[i];
      if (c === '[') depth++;
      else if (c === ']' && depth > 0) depth--;
      else if ((c === '!' || c === ':') && depth === 0) return name.slice(0, i).trim();
    }
    return name.trim();
  }

  // What markup a text carries: tags and printf placeholders as written,
  // variables by name ("name" for [name!t], "score" for [score:04d]), how many
  // times each tag is opened minus closed, brackets that begin nothing — and
  // what Python's % formatting meets in it: the placeholders, what they stand
  // for, and the percent signs that begin nothing.
  function parse(s) {
    var m = { tags: Object.create(null), vars: Object.create(null), printf: Object.create(null),
              balance: Object.create(null), stray: Object.create(null),
              formats: [], names: Object.create(null), lone: 0 };
    (s.match(PERCENT) || []).forEach(function (tok) {
      if (tok === '%%') return;
      m.formats.push(tok);
      m.names[formatName(tok)] = true;
    });
    m.lone = count(s.replace(PERCENT, ''), '%');
    (s.match(TOKEN) || []).forEach(function (tok) {
      if (tok === '{{' || tok === '[[' || tok === '%%') return;
      if (tok[0] === '{') {
        bump(m.tags, tok, 1);
        var t = tagName(tok);
        if (t.name[0] === '#' || SELF_CLOSING.indexOf(t.name) >= 0) return;
        bump(m.balance, t.name, t.closing ? -1 : 1);
      } else if (tok[0] === '[') {
        bump(m.vars, varName(tok), 1);
      } else {
        bump(m.printf, tok, 1);
      }
    });
    var rest = s.replace(TOKEN, '');
    ['{', '['].forEach(function (c) { var n = count(rest, c); if (n) m.stray[c] = n; });
    return m;
  }

  // keys that map a has more of than map b
  function lacking(a, b) {
    return Object.keys(a).filter(function (k) { return (b[k] || 0) < a[k]; });
  }
  function edgeSpace(s) { return (/^[ \t\n]/.test(s) ? 'L' : '') + (/[ \t\n]$/.test(s) ? 'R' : ''); }

  // The field grows with its text. Browsers that know `field-sizing: content`
  // do it in CSS; for the rest the height is measured here — and measured
  // again when the width changes, or a page laid out in a narrow or hidden
  // window keeps the height it had then.
  var nativeSizing = !!(window.CSS && CSS.supports && CSS.supports('field-sizing', 'content'));
  function autosize() {
    if (nativeSizing) return;
    text.style.height = 'auto';
    text.style.height = Math.max(84, text.scrollHeight + 2) + 'px';
  }
  window.addEventListener('resize', autosize);
  document.addEventListener('visibilitychange', autosize);

  function insert(s) {
    text.focus();
    var start = text.selectionStart, end = text.selectionEnd;
    text.setRangeText(s, start, end, 'end');
    text.dispatchEvent(new Event('input', { bubbles: true }));
  }

  function setText(s) {
    text.focus();
    text.select();
    // execCommand keeps the browser's undo stack; fall back to a plain assignment
    if (!document.execCommand || !document.execCommand('insertText', false, s)) text.value = s;
    text.dispatchEvent(new Event('input', { bubbles: true }));
  }

  // one line under the field; toks become chips that insert themselves on click
  function note(isError, label, toks) {
    // an approved translation differs from the original on purpose: its
    // remarks are not repeated until the text is touched again
    if (!isError && form.hasAttribute('data-approved') && text.value === initial) return;
    var row = document.createElement('div');
    if (isError) row.className = 'err';
    row.appendChild(document.createTextNode(label + ' '));
    (toks || []).forEach(function (t) {
      var b = document.createElement('span');
      b.className = 'tok';
      b.textContent = t;
      b.dataset.insert = t;
      b.title = 'Вставить в перевод';
      row.appendChild(b);
      row.appendChild(document.createTextNode(' '));
    });
    qa.appendChild(row);
  }

  // Glossary terms of this line: a dashed outline marks one whose translation
  // is not in the field yet. Word endings change, so the first letters are
  // what is looked for ("Сильви" finds "Сильвией").
  function glossary(value) {
    var lower = value.toLowerCase();
    $$('#gloss .gloss-term').forEach(function (chip) {
      var want = (chip.dataset.insert || '').toLowerCase();
      var stem = want.length >= 5 ? want.slice(0, -2) : want;
      chip.classList.toggle('unused', value !== '' && stem !== '' && lower.indexOf(stem) < 0);
    });
  }

  function check() {
    var value = text.value;
    counter.textContent = Array.from(value).length + ' / ' + Array.from(source).length;
    qa.textContent = '';
    glossary(value);
    if (!value) return;

    var src = parse(source), dst = parse(value);

    // errors: Ren'Py will not be able to show the line
    ['{', '['].forEach(function (c) {
      if ((dst.stray[c] || 0) > (src.stray[c] || 0)) {
        note(true, 'Скобка ' + c + ' без пары: Ren\'Py примет её за начало ' + (c === '[' ? 'переменной' : 'тега') +
          '. Чтобы показать саму скобку, удвойте её: ' + c + c);
      }
    });
    // a source with a % of its own that begins nothing comes from a game that
    // has turned the formatting off: its translation is shown as written too
    var foreign = [];
    if (say && !src.lone) {
      if (dst.lone) {
        note(true, 'Одиночный знак %: в реплике Ren\'Py примет его за начало подстановки, и игра остановится с ошибкой ' +
          'или покажет мусор. Чтобы показать сам знак, удвойте его: %%');
      }
      foreign = dst.formats.filter(function (p, i, all) {
        return !src.names[formatName(p)] && all.indexOf(p) === i;
      }).sort();
      if (foreign.length) {
        note(true, 'Подстановки нет в оригинале: ' + foreign.join(' ') +
          '. Вместо неё игра покажет мусор или остановится с ошибкой; если это просто знак процента, удвойте его: %%');
      }
    }
    var unknown = Object.keys(dst.vars).filter(function (v) { return !src.vars[v]; })
      .map(function (v) { return '[' + v + ']'; }).sort();
    if (unknown.length) {
      note(true, 'Переменной нет в оригинале: ' + unknown.join(' ') +
        '. Игра остановится с ошибкой; если это просто текст в скобках, удвойте открывающую: [[');
    }
    var foreignLinks = Object.keys(dst.tags).filter(function (tok) {
      return isLinkTag(tok) && !src.tags[tok];
    }).sort();
    if (foreignLinks.length) {
      note(true, 'Ссылки нет в оригинале: ' + foreignLinks.join(' ') +
        '. Тег {a=…} открывает адрес или запускает действие в игре — добавлять его в перевод нельзя');
    }
    var open = [], closed = [];
    Object.keys(dst.balance).forEach(function (name) {
      var bal = dst.balance[name];
      if (bal === 0 || bal === (src.balance[name] || 0)) return;
      if (bal > 0) open.push('{' + name + '}'); else closed.push('{/' + name + '}');
    });
    if (open.length) note(true, 'Тег открыт, но не закрыт: ' + open.sort().join(' '));
    if (closed.length) note(true, 'Закрывающий тег без открывающего: ' + closed.sort().join(' '));

    // warnings: the line will show, but perhaps not as meant
    var missing = lacking(src.tags, dst.tags)
      .concat(lacking(src.vars, dst.vars).map(function (v) { return '[' + v + ']'; }))
      .concat(lacking(src.printf, dst.printf)).sort();
    if (missing.length) note(false, 'В переводе не хватает:', missing);
    var extra = lacking(dst.tags, src.tags).filter(function (tok) {
      return foreignLinks.indexOf(tok) < 0; // or it is an error, above
    }).concat(lacking(dst.printf, src.printf).filter(function (p) {
      return foreign.indexOf(p) < 0; // or it is an error, above
    })).sort();
    if (extra.length) note(false, 'Нет в оригинале: ' + extra.join(' '));

    var have = count(value, '\n'), want = count(source, '\n');
    if (have !== want) note(false, 'Переносов строки: ' + have + ', в оригинале — ' + want);
    if (edgeSpace(value) !== edgeSpace(source)) note(false, 'Пробелы в начале или в конце не такие, как в оригинале');
    if (value.indexOf('  ') >= 0 && source.indexOf('  ') < 0) note(false, 'Есть двойной пробел');
    var s = Array.from(source).length, t = Array.from(value).length;
    if (t > 2 * s && t - s >= 40) {
      note(false, 'Перевод больше чем вдвое длиннее оригинала (' + t + ' и ' + s + ' знаков) — может не поместиться на экране');
    }
  }

  text.addEventListener('input', function () { autosize(); check(); });
  autosize();
  check();
  text.setSelectionRange(text.value.length, text.value.length);

  // clicking a token (in the source or in a warning) inserts it at the cursor
  document.addEventListener('click', function (e) {
    var tok = e.target.closest('#source .tok, #qa .tok, #gloss .gloss-term');
    if (tok) { insert(tok.dataset.insert || tok.textContent); return; }
    var use = e.target.closest('[data-use]');
    if (use) setText(use.dataset.use);
  });
  $('#copy-source').addEventListener('click', function () { setText(source); });

  function submit(action) {
    var btn = $('button[name=action][value="' + action + '"]', form);
    if (btn) form.requestSubmit(btn);
  }
  function go(key) {
    var a = $('[data-key="' + key + '"][href]');
    if (a) a.click();
  }

  document.addEventListener('keydown', function (e) {
    var mod = e.ctrlKey || e.metaKey;
    if (mod && e.key === 'Enter') { e.preventDefault(); submit(e.shiftKey ? 'approve_next' : 'next'); }
    else if (mod && !e.shiftKey && !e.altKey && e.code === 'KeyS') { e.preventDefault(); submit('save'); }
    else if (e.altKey && !mod && e.key === 'ArrowUp') { e.preventDefault(); go('prev'); }
    else if (e.altKey && !mod && e.key === 'ArrowDown') { e.preventDefault(); go('next'); }
    else if (e.altKey && !mod && e.code === 'KeyU') { e.preventDefault(); go('next-untr'); }
    else if (e.altKey && !mod && e.code === 'KeyC') { e.preventDefault(); setText(source); }
    else if (e.altKey && !mod && e.code === 'KeyM') {
      var ask = $('[data-key="suggest"]:not([disabled])');
      if (ask) { e.preventDefault(); ask.click(); }
    }
  });

  // do not lose typed text by accident
  form.addEventListener('submit', function () { submitting = true; });
  window.addEventListener('beforeunload', function (e) {
    if (!submitting && text.value !== initial) { e.preventDefault(); e.returnValue = ''; }
  });
})();
