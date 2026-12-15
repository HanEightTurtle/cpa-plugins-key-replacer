const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const test = require('node:test');
const vm = require('node:vm');

const script = readFileSync(`${__dirname}/index.html`, 'utf8').match(/<script>([\s\S]*?)<\/script>/)[1];
const mapping = '/v0/management/keyword-replacer/mapping-files';
const stats = '/v0/management/keyword-replacer/stats';
const host = 'management.example';
const origin = `https://${host}`;
const fileURL = (file) => `${mapping}?file=${encodeURIComponent(file)}`;
const settle = () => new Promise(setImmediate);
const files = ['A.json', '工具 2.json'];
const [first, second] = files;
const original = '{"old":"value"}';
const draft = '{"alpha":"bravo"}';
const documentData = (revision, file = '', content = null, names = files, editable = !!file && content !== null, size = 0) => ({
  revision, file, files: names, content, editable, size, config_path: '/CLIProxyAPI/data/keyword-replacer'
});

function storedAuth(options = {}) {
  const state = { apiBase: origin, managementKey: 'test-key', rememberPassword: true, ...options };
  const raw = Buffer.from(JSON.stringify({ state, version: 0 }));
  const key = Buffer.from(`cli-proxy-api-webui::secure-storage|v2|${host}`);
  return 'enc::v2::' + Buffer.from(raw.map((byte, index) => byte ^ key[index % key.length])).toString('base64');
}

function editor(storage = storedAuth()) {
  const elements = new Map();
  const timers = new Map();
  const requests = [];
  let id = 0;
  const window = {
    parent: {},
    addEventListener() {},
    location: { origin, host },
    atob,
    setInterval() {},
    clearInterval() {},
    setTimeout(callback) {
      timers.set(++id, callback);
      return id;
    },
    clearTimeout: (timer) => timers.delete(timer)
  };
  const createNode = (tagName = 'div') => ({
    tagName,
    children: [],
    options: [],
    value: '',
    textContent: '',
    className: '',
    hidden: false,
    disabled: false,
    checked: false,
    open: false,
    type: '',
    colSpan: 1,
    appendChild(child) { this.children.push(child); return child; },
    addEventListener(name, callback) { this[name] = callback; },
    setAttribute(name, value) { this[name] = value; },
    replaceChildren(...options) { this.options = options; this.children = options; },
    showModal() { this.open = true; },
    close() { this.open = false; },
    focus() {},
    select() {}
  });
  const element = (key) => {
    if (!elements.has(key)) elements.set(key, createNode());
    return elements.get(key);
  };
  vm.runInNewContext(script, {
    window, document: { getElementById: element, createElement: (tag) => createNode(tag) },
    localStorage: { getItem(key) { assert.equal(key, 'cli-proxy-auth'); return storage; } },
    URL, Headers, TextDecoder, TextEncoder, AbortController,
    fetch: (path, options) => new Promise((resolve, reject) => {
      const request = {
        path, ...options,
        fail: reject,
        reply(status, data) {
          resolve({ status, ok: status < 300, text: async () => JSON.stringify(data) });
        }
      };
      requests.push(request);
      // Stats replies are independent of the editor mutations.
      if (path === stats) request.reply(200, { mapping_count: 2 });
      options.signal.addEventListener('abort', () => reject(new DOMException('The operation was aborted.', 'AbortError')), { once: true });
    })
  });
  return {
    element, requests,
    last() { return requests.filter(({ path }) => path !== stats).at(-1); },
    timeout() {
      const [callback] = timers.values();
      callback();
    }
  };
}

async function connected(names = files) {
  const ui = editor();
  const list = ui.last();
  assert.equal(list.path, `${mapping}?view=list`);
  assert.equal(list.headers.get('Authorization'), 'Bearer test-key');
  assert.equal(list.redirect, 'error');
  list.reply(200, documentData('list', '', null, names));
  await settle();
  ui.preview = ui.last();
  assert.equal(ui.preview.path, mapping);
  return ui;
}

function select(ui, file) {
  ui.element('mappingFile').value = file;
  return ui.element('mappingFile').change();
}

async function editing() {
  const ui = await connected();
  const reading = select(ui, first);
  assert.equal(ui.last().path, fileURL(first));
  ui.last().reply(200, documentData('first', first, original));
  await reading;
  ui.preview.reply(200, documentData('list', '', '{}'));
  await settle();
  ui.element('editToggleButton').click();
  ui.element('editor').value = draft;
  assert.equal(ui.element('saveButton').disabled, false);
  return ui;
}

function assertPost(ui, change) {
  const post = ui.last();
  assert.equal(post.path, mapping);
  assert.equal(post.method, 'POST');
  assert.equal(post.headers.get('Authorization'), 'Bearer test-key');
  assert.deepEqual(JSON.parse(post.body), change);
  return post;
}

function submitName(ui, action, name) {
  ui.element(`${action}Button`).click();
  ui.element('fileName').value = name;
  return ui.element('fileForm').submit({ preventDefault() {} });
}

test('CPAMP v1.14.11 reads only same-origin v2 remembered login storage', () => {
  for (const storage of [null, 'enc::v1::ignored', '{"state":{"managementKey":"old"}}',
    storedAuth({ apiBase: 'https://other.example' }), storedAuth({ rememberPassword: false })]) {
    const ui = editor(storage);
    assert.equal(ui.requests.length, 0);
    assert.match(ui.element('connectionStatus').textContent, /v1\.14\.11/);
  }
});

test('a listing can select a large file or a small file without loading the merged preview', async () => {
  const ui = await connected();
  assert.deepEqual(Array.from(ui.element('mappingFile').options, (option) => option.textContent), ['选择映射文件', '合并映射', ...files]);
  assert.equal(ui.element('editor').hidden, true);
  const reading = select(ui, first);
  ui.last().reply(200, documentData('list', first, null, files, false, 4194305));
  await reading;
  assert.equal(ui.element('saveButton').disabled, true);
  for (const button of ['createButton', 'renameButton', 'deleteButton', 'orderButton']) {
    assert.equal(ui.element(button).disabled, false);
  }
  assert.match(ui.element('editorStatus').textContent, /4 MiB/);

  const small = select(ui, second);
  assert.equal(ui.last().path, fileURL(second));
  ui.last().reply(200, documentData('list', second, original));
  await small;
  assert.equal(ui.element('editor').value, original);
  assert.equal(ui.element('editToggleButton').disabled, false);
  ui.element('editToggleButton').click();
  assert.equal(ui.element('saveButton').disabled, false);
  ui.element('editor').value = draft;
  ui.preview.reply(200, documentData('stale', '', '{}'));
  await settle();
  assert.equal(ui.element('mappingFile').value, second);
  assert.equal(ui.element('editor').value, draft);
});

test('cancel and failed target reads leave the original selection and draft', async () => {
  const ui = await editing();
  const previous = ui.last();
  select(ui, second);
  assert.equal(ui.element('draftDialog').open, true);
  ui.element('cancelDraft').click();
  assert.equal(ui.last(), previous);
  assert.equal(ui.element('mappingFile').value, first);
  assert.equal(ui.element('editor').value, draft);

  select(ui, second);
  const reading = ui.element('discardDraft').click();
  ui.last().reply(404, { error: { code: 'file_missing', message: 'Missing target' } });
  await reading;
  assert.equal(ui.element('mappingFile').value, first);
  assert.equal(ui.element('editor').value, draft);
  assert.equal(ui.element('saveButton').disabled, false);
});

test('save and continue uses the new revision for create', async () => {
  const ui = await editing();
  submitName(ui, 'create', 'new');
  assert.equal(ui.element('draftDialog').open, true);
  const creating = ui.element('saveDraft').click();
  assertPost(ui, { action: 'update', file: first, content: draft, revision: 'first' })
    .reply(200, documentData('saved', first, draft + '\n'));
  await settle();
  assertPost(ui, { action: 'create', file: 'new.json', revision: 'saved' })
    .reply(200, documentData('created', 'new.json', '{}\n', [...files, 'new.json']));
  await creating;
  assert.equal(ui.element('mappingFile').value, 'new.json');
  assert.equal(ui.element('editor').value, '{}\n');
});

test('a same-name create after discard keeps the original draft and revision', async () => {
  const ui = await editing();
  submitName(ui, 'create', second);
  const creating = ui.element('discardDraft').click();
  assertPost(ui, { action: 'create', file: second, revision: 'first' })
    .reply(409, { error: { code: 'file_exists', message: 'Name already in use' } });
  await creating;
  assert.equal(ui.element('fileDialog').open, true);
  assert.equal(ui.element('fileDialogStatus').textContent, 'Name already in use');
  assert.equal(ui.element('editor').value, draft);
  ui.element('fileName').value = 'other';
  ui.element('fileForm').submit({ preventDefault() {} });
  const retry = ui.element('discardDraft').click();
  assertPost(ui, { action: 'create', file: 'other.json', revision: 'first' })
    .reply(200, documentData('created', 'other.json', '{}', [...files, 'other.json']));
  await retry;
  assert.equal(ui.element('editor').value, '{}');
});

for (const failure of ['conflict', 'timeout', 'network failure']) {
  test(`save and continue stops on ${failure} and leaves the draft for reload`, async () => {
    const ui = await editing();
    select(ui, second);
    const saving = ui.element('saveDraft').click();
    const post = assertPost(ui, { action: 'update', file: first, content: draft, revision: 'first' });
    if (failure === 'conflict') post.reply(409, { error: { code: 'config_changed', message: 'Revision changed' } });
    else if (failure === 'timeout') ui.timeout();
    else post.fail(new TypeError('Failed to fetch'));
    await saving;
    assert.equal(ui.last(), post);
    assert.equal(ui.element('editorStatus').textContent, failure === 'conflict' ? 'Revision changed' : '请求失败，结果未知。请重新加载后再操作。');
    assert.equal(ui.element('mappingFile').value, first);
    assert.equal(ui.element('editor').value, draft);
    assert.equal(ui.element('saveButton').disabled, true);
    assert.equal(ui.element('reloadButton').disabled, false);
    await ui.element('saveButton').click();
    assert.equal(ui.last(), post);

    ui.element('reloadButton').click();
    assert.equal(ui.element('saveDraft').disabled, true);
    const loading = ui.element('discardDraft').click();
    assert.equal(ui.last().path, fileURL(first));
    ui.last().reply(200, documentData('fresh', first, original));
    await loading;
    assert.equal(ui.element('editor').value, original);
    assert.equal(ui.element('saveButton').disabled, false);
  });
}

test('save and continue loads the selected file or reloads after a successful save', async () => {
  for (const target of [first, second]) {
    const ui = await editing();
    if (target === first) ui.element('reloadButton').click();
    else select(ui, target);
    const next = ui.element('saveDraft').click();
    assertPost(ui, { action: 'update', file: first, content: draft, revision: 'first' })
      .reply(200, documentData('saved', first, draft + '\n'));
    await settle();
    assert.equal(ui.last().path, fileURL(target));
    ui.last().reply(200, documentData('saved', target, '{}'));
    await next;
    assert.equal(ui.element('mappingFile').value, target);
    assert.equal(ui.element('editor').value, '{}');
  }
});

test('rename and reorder preserve the draft, and delete confirmation mentions it', async () => {
  const ui = await editing();
  const renaming = submitName(ui, 'rename', 'renamed');
  const renamed = 'renamed.json';
  assertPost(ui, { action: 'rename', file: first, new_name: renamed, revision: 'first' })
    .reply(200, documentData('renamed', renamed, original, [renamed, second]));
  await renaming;
  assert.equal(ui.element('editor').value, draft);

  ui.element('orderButton').click();
  ui.element('priorityList').selectedIndex = 1;
  ui.element('moveUpButton').click();
  const order = [second, renamed];
  const reordering = ui.element('saveOrderButton').click();
  assertPost(ui, { action: 'reorder', file: renamed, order, revision: 'renamed' })
    .reply(200, documentData('ordered', renamed, original, order));
  await reordering;
  assert.equal(ui.element('editor').value, draft);

  ui.element('deleteButton').click();
  assert.match(ui.element('fileDialogMessage').textContent, /未保存/);
  ui.element('cancelFileChange').click();
  assert.equal(ui.element('editor').value, draft);
});

test('a truncated merged preview stays read-only and explains itself', async () => {
  const ui = await connected();
  ui.preview.reply(200, { ...documentData('list', '', null), truncated: true });
  await settle();
  assert.equal(ui.element('editor').value, '');
  assert.equal(ui.element('editor').readOnly, true);
  assert.equal(ui.element('saveButton').disabled, true);
  assert.match(ui.element('editorStatus').textContent, /超过 4 MiB/);
});

test('the default merged preview appears asynchronously and is read-only', async () => {
  const ui = await connected();
  assert.equal(ui.element('mappingFile').disabled, false);
  assert.equal(ui.element('editor').hidden, true);
  ui.preview.reply(200, documentData('list', '', original));
  await settle();
  assert.equal(ui.element('editor').value, original);
  assert.equal(ui.element('editor').readOnly, true);
  assert.equal(ui.element('saveButton').disabled, true);
});

test('risky mappings render an advisory warning panel', async () => {
  const ui = await connected();
  assert.equal(ui.element('warningPanel').hidden, true);
  ui.preview.reply(200, {
    ...documentData('list', '', original),
    warnings: [
      {
        request_preview: 'CA…0>',
        upstream_preview: 'Br…29',
        request_risks: ['shell', 'quoting'],
        upstream_risks: ['unicode']
      },
      {
        file: 'other.json',
        request_preview: 'a…z',
        upstream_preview: 'b…c',
        request_risks: ['shell']
      }
    ],
    warning_count: 3,
    warnings_truncated: true
  });
  await settle();
  assert.equal(ui.element('warningPanel').hidden, false);
  assert.match(ui.element('warningSummary').textContent, /共 3 条/);
  assert.match(ui.element('warningSummary').textContent, /显示前 2 条/);
  const items = ui.element('warningList').options;
  assert.equal(items.length, 2);
  assert.match(items[0].textContent, /shell 元字符/);
  assert.match(items[0].textContent, /Unicode 异常/);
  assert.match(items[1].textContent, /other\.json/);

  const reading = select(ui, first);
  ui.last().reply(200, { ...documentData('first', first, original), warnings: [], warning_count: 0 });
  await reading;
  assert.equal(ui.element('warningPanel').hidden, true);
});

test('the default view is a read-only mapping table and edit mode reveals the editor', async () => {
  const ui = await connected();
  ui.preview.reply(200, documentData('list', '', original));
  await settle();
  assert.equal(ui.element('editor').hidden, true);
  assert.equal(ui.element('displayPanel').hidden, false);
  const rows = ui.element('mappingTableBody').options;
  assert.equal(rows.length, 1);
  assert.equal(rows[0].children[1].textContent, 'old');
  assert.equal(rows[0].children[2].textContent, 'value');
  ui.element('mappingSearch').value = 'old';
  ui.element('mappingSearch').input();
  assert.equal(ui.element('mappingTableBody').options.length, 1);

  const reading = select(ui, first);
  ui.last().reply(200, documentData('first', first, original));
  await reading;
  ui.element('editToggleButton').click();
  assert.equal(ui.element('editor').hidden, false);
  assert.equal(ui.element('displayPanel').hidden, true);
  assert.equal(ui.element('saveButton').disabled, false);
});

test('batch quick add previews recommendations and writes the selected file', async () => {
  const ui = await connected();
  const reading = select(ui, first);
  ui.last().reply(200, documentData('first', first, original));
  await reading;
  ui.preview.reply(200, documentData('list', '', '{}'));
  await settle();

  ui.element('quickInput').value = 'Secret$1\nAnother2';
  ui.element('quickGenerateButton').click();
  const recommendRequest = ui.last();
  assert.equal(recommendRequest.path, '/v0/management/keyword-replacer/recommend');
  assert.deepEqual(JSON.parse(recommendRequest.body), {
    file: first,
    overwrite: false,
    items: [{ value: 'Secret$1', nonce: 0 }, { value: 'Another2', nonce: 0 }]
  });
  recommendRequest.reply(200, { items: [
    { request: 'Secret$1', upstream: 'Tq7ret$1', request_risks: ['shell'], upstream_risks: ['shell'] },
    { request: 'Another2', upstream: 'Bnoter2' }
  ] });
  await settle();
  assert.equal(ui.element('quickTableBody').options.length, 2);
  assert.equal(ui.element('quickAddButton').disabled, false);

  ui.element('quickAddButton').click();
  const content = `${JSON.stringify({ old: 'value', 'Secret$1': 'Tq7ret$1', Another2: 'Bnoter2' }, null, 2)}\n`;
  const post = assertPost(ui, { action: 'update', file: first, revision: 'first', content });
  post.reply(200, documentData('saved', first, content));
  await settle();
  assert.equal(ui.element('quickPreview').hidden, true);
  assert.equal(ui.element('quickInput').value, '');
});

test('whole-file recommendation previews replacements and confirms the update', async () => {
  const ui = await connected();
  const reading = select(ui, first);
  ui.last().reply(200, documentData('first', first, original));
  await reading;
  ui.preview.reply(200, documentData('list', '', '{}'));
  await settle();

  ui.element('wholeFileButton').click();
  const recommendRequest = ui.last();
  assert.equal(recommendRequest.path, '/v0/management/keyword-replacer/recommend');
  assert.deepEqual(JSON.parse(recommendRequest.body), {
    file: first,
    overwrite: true,
    items: [{ value: 'old', nonce: 0 }]
  });
  recommendRequest.reply(200, { items: [
    { request: 'old', upstream: 'pvg', request_risks: [], upstream_risks: [] }
  ] });
  await settle();
  assert.equal(ui.element('recommendDialog').open, true);
  assert.equal(ui.element('recommendTableBody').options.length, 1);

  ui.element('recommendConfirm').click();
  const content = `${JSON.stringify({ old: 'pvg' }, null, 2)}\n`;
  const post = assertPost(ui, { action: 'update', file: first, revision: 'first', content });
  post.reply(200, documentData('saved', first, content));
  await settle();
  assert.equal(ui.element('recommendDialog').open, false);
});

test('draft preview highlights exact UTF-8 spans and never saves the file', async () => {
  const ui = await editing();
  ui.element('sampleText').value = '词 alpha bravo';
  ui.element('useDraft').checked = true;
  const pending = ui.element('runSample').click();
  const req = ui.last();
  assert.equal(req.path, '/v0/management/keyword-replacer/preview');
  assert.deepEqual(JSON.parse(req.body), {mode:'text', text:'词 alpha bravo', content:draft, file:first, revision:'first'});
  req.reply(200, {masked:'词 bravo bravo',restored:'词 alpha alpha',equal:false,count:1,
    hits:[{input_start:4, output_start:4, request:'alpha', upstream:'bravo', file:first}]});
  await pending;
  const marked = ui.element('sampleOriginal').children.find(child => child.tagName === 'mark');
  assert.equal(marked.textContent, 'alpha');
  assert.match(ui.element('sampleStatus').textContent, /不同/);
  assert.match(ui.element('sampleHits').textContent, /A.json/);
  assert.equal(ui.element('editor').value, draft);
  assert.equal(ui.last(), req);
  ui.element('clearSample').click();
  assert.equal(ui.element('sampleOutput').hidden, true);
  assert.equal(ui.element('sampleOriginal').children.length, 0);
});

test('a stale simulation cannot overwrite an edited sample', async () => {
  const ui = await editing();
  ui.element('sampleText').value = 'private';
  ui.element('sampleMode').value = 'stream';
  ui.element('chunkSize').value = '3';
  const pending = ui.element('runSample').click();
  const req = ui.last();
  assert.deepEqual(JSON.parse(req.body), {text:'private',mode:'stream',chunk_size:3});
  ui.element('sampleText').value = 'latest';
  ui.element('sampleText').input();
  req.reply(200, {masked:'public',restored:'public',equal:false,count:1,chunks:2,hits:[]});
  await pending;
  assert.equal(ui.element('sampleOutput').hidden, true);
  assert.equal(ui.element('runSample').disabled, false);
});

test('only explicit disk application publishes changes, with the current revision', async () => {
  const ui = await connected();
  const status = {version:'0.8.0',loaded_at:1,active:{effective:1},disk:{total:2,shadowed:0},in_sync:false};
  ui.preview.reply(200, {...documentData('rev', '',original),status});
  await settle();
  assert.match(ui.element('loadState').textContent,/磁盘内容已变化/);
  assert.equal(ui.element('applyDisk').hidden, false);
  const apply = ui.element('applyDisk').click();
  const req = assertPost(ui,{action:'reload',file:'',revision:'rev'});
  req.reply(200,{...documentData('published','',draft),status:{...status,in_sync:true}});
  await apply;
  assert.equal(ui.element('applyDisk').hidden,true);
  assert.match(ui.element('loadState').textContent,/一致/);
});

test('usage details are opt-in, drill down by filename and require confirmation for reset', async () => {
  const ui = await connected();
  ui.preview.reply(200,documentData('ready','',original));
  await settle();
  assert.equal(ui.requests.filter(r => r.path.includes('view=details')).length,0);
  ui.element('usagePanel').open = true;
  const opened = ui.element('usagePanel').toggle();
  const data = {page:1, models:{demo:2}, protocols:{openai:2},fields:{text:2}, diagnostics:{prefix_conflict:1},
    files:[{file:first,total:1,used:1,hits:2,last:5}],recent:[{model:'demo',protocol:'openai',hits:2,time:5,fields:{text:2}}]};
  ui.last().reply(200,data);
  await opened;
  assert.match(ui.element('diagnostics').textContent,/已发送前缀/);
  assert.equal(ui.element('recentHits').children.length,1);
  const drill = ui.element('fileUsage').children[0].children[0].children[0].click();
  assert.equal(ui.last().path,stats+'?view=details&file=A.json&page=1');
  ui.last().reply(200,{...data,total:1,terms:[{word:'<script>',hits:2,last:5}]});
  await drill;
  assert.equal(ui.element('termUsage').children[0].children[0].textContent,'<script>');
  const count = ui.requests.length;
  ui.element('resetStats').click();
  ui.element('cancelReset').click();
  assert.equal(ui.requests.length,count);
  ui.element('resetStats').click();
  const reset = ui.element('confirmReset').click();
  assert.equal(ui.last().path,stats+'/reset');
  assert.deepEqual(JSON.parse(ui.last().body),{confirm:true});
  ui.last().reply(200,{});
  await settle();
  ui.last().reply(200,{files:[],page:1});
  await reset;
  assert.equal(ui.element('termUsagePanel').hidden,true);
  assert.match(ui.element('diagnostics').textContent,/暂无/);
});
