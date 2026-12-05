import { getControlToken, setControlToken } from '../api/control-auth';
import { icon } from '../components/icons';
import { toast } from '../components/toast';

export function mountAccessCredentialsPage(container: HTMLElement): () => void {
  let unmounted = false;
  let pending: AbortController | undefined;

  function render() {
    const currentToken = getControlToken();
    container.innerHTML = `
      <div class="page-container fade-in">
        <header class="pb-1">
          <h2 class="settings-subpage-title">访问凭据</h2>
        </header>

        <section class="card p-4 flex flex-col gap-4">
          <div>
            <h2 class="text-sm font-semibold text-foreground">API / 控制平面访问凭据</h2>
            <p class="text-xs text-muted mt-0.5">所有管理访问（包括本机浏览器）均需要管理 Token。请填写服务端已有的管理控制令牌。</p>
            <p class="text-xs text-muted mt-1">运行中的服务优先由部署者执行 <code>frostctl bootstrap init</code> 初始化；本机管理不可用时，设置 FROSTAGENT_BOOTSTRAP_CONTROL_TOKEN 后重启服务，再在此填写生成的 Token。</p>
            <p class="text-xs text-muted mt-1">凭据仅保存在当前浏览器，用于访问此站点的管理 API 和直接对话；此处不会修改服务端令牌。</p>
          </div>

          <div class="flex flex-col gap-2.5">
            <label for="control-token-input" class="text-xs font-medium">管理 Token</label>
            <div class="flex items-center gap-2">
              <input id="control-token-input" type="password" class="input text-xs flex-1 min-w-0"
                placeholder="输入管理 Token（留空清除）" autocomplete="off" spellcheck="false" aria-describedby="control-token-feedback" />
              <button id="toggle-token-visibility" class="btn btn-secondary btn-sm" type="button" title="切换可见性" aria-label="显示或隐藏管理 Token" aria-pressed="false">
                ${icon('eye', 'w-3.5 h-3.5')}
              </button>
            </div>
            <div class="flex items-center justify-between gap-2 flex-wrap pt-1">
              <span id="control-token-status" class="text-xs ${currentToken ? 'text-emerald-500 font-medium' : 'text-muted'}">
                ${currentToken ? '已保存 Token（尚未验证）' : '未设置 Token；请先填写管理凭据'}
              </span>
              <div class="flex gap-2">
                <span id="clear-token-action"${currentToken ? '' : ' hidden'}>
                  <button id="clear-token-btn" type="button" class="btn btn-ghost btn-sm text-destructive text-xs">清除</button>
                </span>
                <button id="save-token-btn" type="button" class="btn btn-primary btn-sm text-xs">保存凭据</button>
              </div>
            </div>
            <p id="control-token-feedback" class="text-xs" role="status" aria-live="polite"></p>
          </div>
        </section>
      </div>
    `;

    const tokenInput = container.querySelector<HTMLInputElement>('#control-token-input')!;
    tokenInput.value = currentToken;
    const toggleButton = container.querySelector<HTMLButtonElement>('#toggle-token-visibility')!;
    toggleButton.addEventListener('click', () => {
      if (unmounted) return;
      tokenInput.type = tokenInput.type === 'password' ? 'text' : 'password';
      toggleButton.setAttribute('aria-pressed', String(tokenInput.type === 'text'));
    });
    const saveButton = container.querySelector<HTMLButtonElement>('#save-token-btn')!;
    const clearAction = container.querySelector<HTMLElement>('#clear-token-action')!;
    const clearButton = container.querySelector<HTMLButtonElement>('#clear-token-btn')!;
    const status = container.querySelector<HTMLElement>('#control-token-status')!;
    const feedback = container.querySelector<HTMLElement>('#control-token-feedback')!;
    const clear = () => {
      setControlToken('');
      tokenInput.value = '';
      tokenInput.type = 'password';
      tokenInput.removeAttribute('aria-invalid');
      toggleButton.setAttribute('aria-pressed', 'false');
      clearAction.hidden = true;
      status.classList.remove('text-emerald-500', 'font-medium');
      status.classList.add('text-muted');
      status.textContent = '未设置 Token；请先填写管理凭据';
      feedback.classList.remove('text-destructive');
      feedback.textContent = '访问凭据已清除';
      toast.success('访问凭据已清除');
    };
    clearButton.addEventListener('click', () => {
      if (!unmounted && !pending) clear();
    });
    tokenInput.addEventListener('input', () => {
      feedback.textContent = '';
      tokenInput.removeAttribute('aria-invalid');
    });
    saveButton.addEventListener('click', async () => {
      if (unmounted || pending) return;
      const token = tokenInput.value.trim();
      if (!token) {
        if (getControlToken()) {
          clear();
        } else {
          tokenInput.setAttribute('aria-invalid', 'true');
          feedback.classList.add('text-destructive');
          feedback.textContent = '请输入管理 Token';
        }
        return;
      }

      const controller = new AbortController();
      pending = controller;
      const timeout = window.setTimeout(() => controller.abort(), 10_000);
      saveButton.disabled = true;
      saveButton.setAttribute('aria-busy', 'true');
      saveButton.innerHTML = '<span class="spinner inline-block size-3.5" aria-hidden="true"></span> 验证中…';
      tokenInput.readOnly = true;
      tokenInput.removeAttribute('aria-invalid');
      clearButton.disabled = true;
      feedback.classList.remove('text-destructive');
      feedback.textContent = '正在验证凭据…';

      let outcome: 'valid' | 'invalid' | 'unavailable' = 'unavailable';
      try {
        // Verify the draft directly without using the previous browser credential
        // or raising the global authentication warning for a rejected draft.
        const response = await fetch('/api/version', {
          headers: { Authorization: `Bearer ${token}` },
          cache: 'no-store',
          mode: 'same-origin',
          redirect: 'error',
          signal: controller.signal,
        });
        if (response.status === 401 || response.status === 403) {
          outcome = 'invalid';
        } else if (response.ok && typeof (await response.json())?.version === 'string') {
          outcome = 'valid';
        }
      } catch {
        // Network errors, timeouts and unexpected responses are not invalid tokens.
      } finally {
        window.clearTimeout(timeout);
        pending = undefined;
      }
      if (unmounted) return;
      saveButton.textContent = '保存凭据';
      saveButton.disabled = false;
      saveButton.removeAttribute('aria-busy');
      tokenInput.readOnly = false;
      clearButton.disabled = false;
      if (outcome === 'valid' && !controller.signal.aborted) {
        setControlToken(token);
        if (getControlToken() === token) {
          tokenInput.value = token;
          tokenInput.type = 'password';
          toggleButton.setAttribute('aria-pressed', 'false');
          clearAction.hidden = false;
          status.classList.remove('text-muted');
          status.classList.add('text-emerald-500', 'font-medium');
          status.textContent = '✓ 已验证并保存 Token';
          feedback.textContent = '访问凭据已验证并保存';
          toast.success(feedback.textContent);
          return;
        }
        feedback.textContent = '凭据已通过验证，但浏览器无法保存。';
      } else if (outcome === 'invalid' && !controller.signal.aborted) {
        feedback.textContent = '管理凭据无效，未保存。';
        tokenInput.setAttribute('aria-invalid', 'true');
      } else {
        feedback.textContent = '暂时无法验证凭据，未保存。请检查服务连接后重试。';
      }
      feedback.classList.add('text-destructive');
    });
  }

  render();
  return () => {
    unmounted = true;
    pending?.abort();
    const tokenInput = container.querySelector<HTMLInputElement>('#control-token-input');
    if (tokenInput) {
      tokenInput.value = '';
      tokenInput.type = 'password';
    }
  };
}
