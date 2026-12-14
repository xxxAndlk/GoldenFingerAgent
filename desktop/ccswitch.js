'use strict';

const api = window.desktopAssistant;
const container = document.querySelector('#provider-list');
const status = document.querySelector('#provider-status');
const gatewayStatus = document.querySelector('#gateway-status');
const usage = document.querySelector('#provider-usage');
const choice = document.querySelector('#model-choice');
const agent = document.querySelector('#model-agent');
const apply = document.querySelector('#model-apply');
const applyStatus = document.querySelector('#model-apply-status');

let models = [];

function setOptions(items) {
  const previous = choice.value;
  choice.replaceChildren();
  if (!items.length) {
    const option = document.createElement('option');
    option.value = '';
    option.textContent = '没有可用模型';
    choice.appendChild(option);
    return;
  }
  for (const model of items) {
    const option = document.createElement('option');
    option.value = model.id;
    option.textContent = `${model.display_name || model.id} · ${model.id}`;
    choice.appendChild(option);
  }
  if (items.some(item => item.id === previous)) choice.value = previous;
}

function renderModels(items) {
  container.replaceChildren();
  if (!items.length) {
    status.textContent = 'Magpie 当前没有启用任何模型。请先在 Magpie 的 Providers / Agents 中选择模型。';
    return;
  }
  for (const model of items) {
    const row = document.createElement('article');
    row.className = 'provider-row';
    const body = document.createElement('div');
    const title = document.createElement('strong');
    title.textContent = model.display_name || model.id;
    const detail = document.createElement('p');
    const meta = [
      model.id,
      model.owned_by ? `来源 ${model.owned_by}` : '',
      model.context_window ? `上下文 ${model.context_window}` : '',
      model.max_output_tokens ? `输出 ${model.max_output_tokens}` : '',
    ].filter(Boolean).join(' · ');
    detail.textContent = meta;
    body.append(title, detail);
    const pick = document.createElement('button');
    pick.className = 'secondary-button';
    pick.textContent = '填入上方';
    pick.addEventListener('click', () => {
      choice.value = model.id;
      applyStatus.textContent = `已选择 ${model.id}；确认目标 Agent 后点“写入该 Agent”。`;
    });
    row.append(body, pick);
    container.appendChild(row);
  }
  status.textContent = `共 ${items.length} 个已启用模型`;
}

async function loadProviders() {
  status.textContent = '正在读取 Magpie…';
  gatewayStatus.textContent = '正在连接…';
  container.replaceChildren();
  apply.disabled = true;
  try {
    const result = await api.agentProviders();
    const gateway = result.gateway || {};
    models = Array.isArray(result.models) ? result.models : [];
    if (gateway.available) {
      gatewayStatus.textContent = `已连接 · ${gateway.base_url} · 版本 ${gateway.version || '未知'}${gateway.cli ? ` · CLI ${gateway.cli}` : ''}`;
    } else {
      gatewayStatus.textContent = `未连接：${gateway.error || '请先启动 Magpie'}。模型可能来自 Magpie 配置缓存，启动后才能派发。`;
    }
    renderModels(models);
    setOptions(models);
    const parts = [];
    if (result.quotas) parts.push('额度：\n' + JSON.stringify(result.quotas, null, 2));
    if (result.usage) parts.push('用量：\n' + JSON.stringify(result.usage, null, 2));
    usage.textContent = parts.join('\n\n').slice(0, 12000) || '暂无额度/用量数据。';
    apply.disabled = !models.length;
  } catch (error) {
    gatewayStatus.textContent = `读取失败：${error.message}`;
    status.textContent = '没有读到 Magpie。';
    usage.textContent = '';
  }
}

apply.addEventListener('click', async () => {
  const model = choice.value;
  const target = agent.value;
  if (!model) {
    applyStatus.textContent = '先选择一个模型。';
    return;
  }
  if (!window.confirm(`确认让 ${agent.options[agent.selectedIndex].textContent} 使用\n${model}\n？\n\n会修改该 Agent 的配置文件；正在运行的会话保持原模型。`)) {
    return;
  }
  apply.disabled = true;
  applyStatus.textContent = '正在写入 Agent 配置…';
  try {
    const result = await api.switchAgentProvider(target, model);
    applyStatus.textContent = result.message || `已把 ${target} 配置为 ${model}`;
    await loadProviders();
  } catch (error) {
    applyStatus.textContent = `写入失败：${error.message}`;
    apply.disabled = false;
  }
});

document.querySelector('#providers-load').addEventListener('click', loadProviders);
loadProviders();
