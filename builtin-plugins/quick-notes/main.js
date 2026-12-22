// Latch 内置原生 JS 插件：速记便签（纯 Goja 沙箱 · 主面板与置顶悬浮窗双向同步）
(function () {
  var STORAGE_KEY = 'draft_text_v1';
  var FLOAT_ID = 'quick-notes-float';
  var CMD_PREFIX_RE = /^(?:速记便签|便签|速记|notes|note|bq)(?:$|\s+)/i;

  var draft = '';
  var statusText = '随时输入，自动保存';

  function loadDraft() {
    var saved = utools.dbStorage.getItem(STORAGE_KEY);
    draft = saved ? String(saved) : '';
  }

  function saveDraft(nextText, source) {
    draft = String(nextText || '');
    utools.dbStorage.setItem(STORAGE_KEY, draft);
    statusText = draft.length > 0 ? ('已自动保存 · ' + draft.length + ' 字') : '已清空便签';
    if (source !== 'floating' && typeof utools.syncFloatingText === 'function') {
      utools.syncFloatingText(FLOAT_ID, draft);
    }
  }

  function renderView() {
    utools.render({
      title: '速记便签',
      status: statusText,
      actions: [
        { id: 'open-float', label: '悬浮置顶' },
        { id: 'to-todo', label: '加入待办', primary: true },
        { id: 'clear', label: '清空' }
      ],
      editor: {
        value: draft,
        placeholder: '随手记下想法、临时文案或会议要点，内容自动保存并与悬浮小窗实时同步…'
      }
    });
  }

  utools.onPluginEnter(function (ctx) {
    loadDraft();
    var payload = ctx && ctx.payload ? String(ctx.payload).trim() : '';
    if (payload) {
      var trimmed = payload.replace(CMD_PREFIX_RE, '').trim();
      if (trimmed) {
        var merged = draft ? (draft + '\n' + trimmed) : trimmed;
        saveDraft(merged, 'enter');
      }
    } else {
      statusText = draft ? ('已读取上次内容 · ' + draft.length + ' 字') : '随时输入，自动保存';
    }
    renderView();
  });

  utools.onInput(function (val) {
    saveDraft(val, 'editor');
    renderView();
  });

  if (typeof utools.onFloatingInput === 'function') {
    utools.onFloatingInput(function (ev) {
      if (!ev || (ev.id && ev.id !== FLOAT_ID)) return;
      saveDraft(ev.text, 'floating');
      renderView();
    });
  }

  utools.onAction(function (ev) {
    var actionId = ev && ev.actionId ? String(ev.actionId) : '';
    if (actionId === 'open-float') {
      loadDraft();
      utools.openFloating({
        id: FLOAT_ID,
        kind: 'editor',
        title: '悬浮便签',
        width: 340,
        height: 224,
        alwaysOnTop: true,
        text: draft
      });
      statusText = '已打开置顶悬浮便签（双窗实时同步）';
      renderView();
      return;
    }
    if (actionId === 'to-todo') {
      var text = draft.trim();
      if (!text) {
        statusText = '请先输入便签内容后再加入待办';
        renderView();
        return;
      }
      var lines = text.split('\n');
      var title = lines[0].trim();
      var note = lines.slice(1).join('\n').trim();
      if (title.length > 60) {
        note = text;
        title = title.slice(0, 60) + '…';
      }
      utools.addTodo({
        title: title,
        note: note
      });
      statusText = '已转入待办清单';
      renderView();
      return;
    }
    if (actionId === 'clear') {
      saveDraft('', 'clear');
      renderView();
    }
  });
})();
