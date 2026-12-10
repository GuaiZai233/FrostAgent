import { openDialog } from '../components/dialog';
import { escapeHtml } from '../utils/formatters';

export const qqExtendGroupsKey = 'QQ_EXTEND_MESSAGES_TARGET_GROUPS';
export const qqExtendUsersKey = 'QQ_EXTEND_MESSAGES_TARGET_USERS';

const targetPattern = /^[1-9]\d*$/;

function parseTargets(value: string): string[] {
  return [...new Set(value.split(/[,;\s]+/).filter(Boolean))];
}

// normalizeTargetList is the canonical save form; comparing it on both sides
// avoids rewriting a list that was only re-typed with different separators.
export function normalizeTargetList(value: string): string {
  return parseTargets(value).join(',');
}

function invalidTargets(targets: string[]): boolean {
  return targets.some((id) => !targetPattern.test(id) || BigInt(id) > 9223372036854775807n);
}

export async function openQQExtendConfig(options: {
  groups: string;
  users: string;
  save: (groups: string, users: string) => Promise<void>;
  mounted: (close: () => void) => void;
  closed: () => void;
  active: () => boolean;
}): Promise<void> {
  let saving = false;
  await openDialog({
    title: '配置 qq_extend_messages',
    description: '跨会话发送目标群与目标用户',
    canDismiss: () => !saving,
    bodyHtml: `<form id="qq-extend-form" class="flex flex-col gap-4">
      <div class="form-group"><label class="form-label" for="qq-extend-groups">允许发送到的群号白名单</label>
      <textarea id="qq-extend-groups" class="textarea font-mono" rows="4" placeholder="每行一个群号，也可以用逗号分隔">${escapeHtml(options.groups)}</textarea></div>
      <div class="form-group"><label class="form-label" for="qq-extend-users">允许发送到的 QQ 号白名单（私聊）</label>
      <textarea id="qq-extend-users" class="textarea font-mono" rows="4" placeholder="每行一个 QQ 号，也可以用逗号分隔">${escapeHtml(options.users)}</textarea></div>
      <p class="text-xs text-muted">普通用户只能向白名单中的群或 QQ 号发送和转发；留空则禁止普通用户发送到对应类型的其他会话。机器人管理员不受此白名单限制。保存后立即生效。</p>
      <p id="qq-extend-error" role="alert" class="text-sm text-destructive"></p>
    </form>`,
    footerHtml: '<button type="button" class="btn btn-outline dialog-close-btn">取消</button><button type="submit" form="qq-extend-form" id="qq-extend-save" class="btn btn-primary">保存</button>',
    onMount: (dialog, close) => {
      options.mounted(close);
      const groupsInput = dialog.querySelector<HTMLTextAreaElement>('#qq-extend-groups')!;
      const usersInput = dialog.querySelector<HTMLTextAreaElement>('#qq-extend-users')!;
      const error = dialog.querySelector<HTMLElement>('#qq-extend-error')!;
      const save = dialog.querySelector<HTMLButtonElement>('#qq-extend-save')!;
      dialog.querySelector<HTMLFormElement>('#qq-extend-form')!.onsubmit = async (event) => {
        event.preventDefault();
        if (saving) return;
        error.textContent = '';
        const groups = parseTargets(groupsInput.value);
        const users = parseTargets(usersInput.value);
        if (invalidTargets(groups)) {
          error.textContent = '请输入有效的正整数群号，使用逗号或换行分隔。';
          return;
        }
        if (invalidTargets(users)) {
          error.textContent = '请输入有效的正整数 QQ 号，使用逗号或换行分隔。';
          return;
        }
        saving = true;
        save.disabled = groupsInput.disabled = usersInput.disabled = true;
        try {
          await options.save(groups.join(','), users.join(','));
          if (options.active() && dialog.isConnected) close();
        } catch (err) {
          if (options.active() && dialog.isConnected) error.textContent = String(err);
        } finally {
          saving = false;
          save.disabled = groupsInput.disabled = usersInput.disabled = false;
        }
      };
    },
    onClose: options.closed,
  });
}
