const unlock = document.getElementById('unlock');
const input = document.getElementById('key');
const submit = unlock.querySelector('button');
const refresh = document.getElementById('refresh');
const statusMessage = document.getElementById('status');
const historyView = document.getElementById('history');
const historyURL = '../../../management/model-meta-sync/changelog';
const sessionKey = 'model-meta-sync.management-key';
const refreshInterval = 30_000;
const dateFormat = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'medium', timeStyle: 'medium', hour12: false });
let managementKey = '';
let displayedHistory = '';

function rememberKey(key) {
  managementKey = key;
  try {
    if (key) {
      sessionStorage.setItem(sessionKey, key);
    } else {
      sessionStorage.removeItem(sessionKey);
    }
  } catch {
    // Browser settings may block storage in the embedded page.
  }
}

function element(tag, text) {
  const node = document.createElement(tag);
  node.textContent = text;
  return node;
}

function fieldValue(value) {
  return value == null ? '—' : JSON.stringify(value);
}

function runDetails(run, index) {
  const details = document.createElement('details');
  details.open = index === 0;
  const summary = document.createElement('summary');
  const time = element('time', dateFormat.format(new Date(run.written_at)));
  time.dateTime = run.written_at;
  summary.append(time, element('span', `${run.providers.length} 个供应商 · ${run.changed_fields} 处字段变更`));
  details.append(summary);

  const tableWrap = document.createElement('div');
  tableWrap.className = 'table-wrap';
  tableWrap.tabIndex = 0;
  tableWrap.setAttribute('role', 'region');
  tableWrap.setAttribute('aria-label', `${time.textContent}的字段明细`);
  const table = document.createElement('table');
  const header = table.createTHead().insertRow();
  for (const label of ['供应商', '模型', '字段', '修改前', '修改后']) {
    const cell = element('th', label);
    cell.scope = 'col';
    header.append(cell);
  }
  const body = table.createTBody();
  for (const provider of run.providers) {
    for (const model of provider.changes) {
      for (const change of model.fields) {
        const row = body.insertRow();
        row.insertCell().textContent = provider.name;
        const modelCell = row.insertCell();
        modelCell.append(element('code', model.name));
        if (model.alias && model.alias !== model.name) {
          modelCell.append(element('small', model.alias));
        }
        row.insertCell().append(element('code', change.field));
        row.insertCell().append(element('code', fieldValue(change.before)));
        row.insertCell().append(element('code', fieldValue(change.after)));
      }
    }
  }
  tableWrap.append(table);
  details.append(tableWrap);
  return details;
}

async function loadHistory(key, background = false) {
  if (!key || refresh.disabled) return;
  submit.disabled = refresh.disabled = true;
  if (!background) statusMessage.textContent = '正在加载变更日志…';
  try {
    const response = await fetch(historyURL, {
      headers: { 'X-Management-Key': key },
      cache: 'no-store',
      credentials: 'omit',
      redirect: 'error',
    });
    if (response.status === 401 || response.status === 403) {
      rememberKey('');
      input.value = '';
      displayedHistory = '';
      historyView.replaceChildren();
      unlock.hidden = false;
      refresh.hidden = true;
      statusMessage.textContent = '无法通过 CPA 管理认证，请检查管理密钥和管理访问权限。';
      input.focus();
      return;
    }
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const { runs } = await response.json();
    const serialized = JSON.stringify(runs);
    if (displayedHistory !== serialized) {
      historyView.replaceChildren(...runs.map(runDetails));
      displayedHistory = serialized;
    }
    rememberKey(key);
    input.value = '';
    unlock.hidden = true;
    refresh.hidden = false;
    const status = runs.length ? `最近 ${runs.length} 次写入` : '暂无已写入的模型元数据变更。';
    if (statusMessage.textContent !== status) statusMessage.textContent = status;
  } catch {
    statusMessage.textContent = '加载变更日志失败，请重试。';
  } finally {
    submit.disabled = refresh.disabled = false;
  }
}

unlock.addEventListener('submit', (event) => {
  event.preventDefault();
  void loadHistory(input.value.trim());
});

refresh.addEventListener('click', () => void loadHistory(managementKey));

function refreshVisibleHistory() {
  if (!document.hidden) void loadHistory(managementKey, true);
}

document.addEventListener('visibilitychange', refreshVisibleHistory);
window.addEventListener('pageshow', (event) => {
  if (event.persisted) refreshVisibleHistory();
});
window.setInterval(refreshVisibleHistory, refreshInterval);

try {
  managementKey = sessionStorage.getItem(sessionKey) || '';
} catch {
  // The page can still use the key in memory when browser storage is unavailable.
}
if (managementKey) {
  unlock.hidden = true;
  refresh.hidden = false;
  void loadHistory(managementKey);
}
