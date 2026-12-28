<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { DeleteOutlined, InfoCircleOutlined, PlusOutlined } from '@ant-design/icons-vue'
import { PROTOCOLS } from '@/api/types'
import { type ChannelKeyDraft, keyDraftErrors, nextKeyDraft } from './channelKeys'

const props = defineProps<{
  modelValue: ChannelKeyDraft[]
  modelOptions: string[]
  channelProtocol: string
  showErrors: boolean
}>()
const emit = defineEmits<{ 'update:modelValue': [ChannelKeyDraft[]] }>()
const keys = computed(() => props.modelValue)
const modelNames = computed(() => [...new Set(props.modelOptions.map(m => m.trim()).filter(Boolean))])
const errors = computed(() => keyDraftErrors(keys.value, modelNames.value))
const protocolOptions = computed(() => {
  const current = PROTOCOLS.find(p => p.value === props.channelProtocol)
  return [{ value: '', label: `跟随渠道 · ${current?.label || props.channelProtocol}` }, ...PROTOCOLS]
})
const panel = ref<HTMLElement>()

function update(index: number, patch: Partial<ChannelKeyDraft>) {
  emit('update:modelValue', keys.value.map((k, i) => i === index ? { ...k, ...patch } : k))
}

async function add() {
  emit('update:modelValue', [...keys.value, nextKeyDraft(keys.value)])
  await nextTick()
  const input = panel.value?.querySelector<HTMLInputElement>('.credential:last-child .key-name')
  input?.focus()
  input?.select()
}

function remove(index: number) {
  if (keys.value.length > 1) emit('update:modelValue', keys.value.filter((_, i) => i !== index))
}

// 改名或删除模型后仍显示失效引用，不能自动把最后一项清空成「全部」。
function choices(key: ChannelKeyDraft) {
  const valid = new Set(modelNames.value)
  return [...new Set([...valid, ...key.models])].map(value => ({
    value, label: valid.has(value) ? value : `${value}（已移除）`
  }))
}
</script>

<template>
  <section ref="panel" class="key-editor" aria-label="上游密钥">
    <header class="key-heading">
      <h3>上游密钥</h3><span class="key-count">{{ keys.length }}</span>
      <a-tooltip title="优先级数字越小越先尝试，相同则按密钥 ID 升序。模型范围留空时，包含今后新增的模型。">
        <InfoCircleOutlined class="key-help" tabindex="0" aria-label="密钥优先级及模型范围说明" />
      </a-tooltip>
      <a-button class="add-key" size="small" @click="add"><PlusOutlined />添加密钥</a-button>
    </header>
    <div class="key-rows">
      <div v-for="(key, index) in keys" :key="key.id ? `saved-${key.id}` : `new-${index}`" class="credential">
        <div class="key-line key-main">
          <a-input class="key-name" :value="key.name" placeholder="密钥名称" :aria-label="`密钥 ${index + 1} 名称`"
            @update:value="(v: string) => update(index, { name: v })" />
          <a-select class="key-protocol" :value="key.protocol || ''" :options="protocolOptions"
            :aria-label="`密钥 ${index + 1} 上游协议`" :dropdown-match-select-width="false"
            @update:value="(v: unknown) => update(index, { protocol: String(v) })" />
          <a-input-number class="key-priority" :value="key.priority" :min="0" :max="9999" :precision="0"
            addon-before="优先级" :aria-label="`密钥 ${index + 1} 优先级`"
            @update:value="(v: unknown) => update(index, { priority: Number(v) || 0 })" />
          <div class="key-actions">
            <a-switch size="small" :checked="key.enabled" :aria-label="`启用密钥 ${index + 1}`"
              @change="(v: unknown) => update(index, { enabled: Boolean(v) })" />
            <span>{{ key.enabled ? '启用' : '停用' }}</span>
            <a-button v-if="keys.length > 1" type="text" size="small" danger :aria-label="`删除密钥 ${index + 1}`"
              title="删除密钥" @click="remove(index)"><DeleteOutlined /></a-button>
          </div>
        </div>
        <div class="key-line key-config">
          <div class="key-auth">
            <a-input-password :value="key.api_key" class="key-secret" :disabled="key.no_auth" autocomplete="new-password"
              :aria-label="`密钥 ${index + 1} API Key`" :name="`upstream-credential-${index}`"
              :placeholder="key.no_auth ? '不发送鉴权信息' : key.api_key_hint ? `已保存 ${key.api_key_hint}，留空不改` : '输入上游 API Key'"
              @update:value="(v: string) => update(index, { api_key: v })" />
            <a-checkbox :checked="!!key.no_auth" :aria-label="`密钥 ${index + 1} 免密`"
              @update:checked="(checked: boolean) => update(index, { no_auth: checked, api_key: '' })">免密</a-checkbox>
          </div>
          <a-select class="key-models" mode="multiple" show-search :value="key.models" :options="choices(key)"
            :max-tag-count="2" :max-tag-text-length="18" :placeholder="key.modelsInvalid ? '请重新指定模型范围' : '模型范围 · 全部模型'" :aria-label="`密钥 ${index + 1} 模型范围`"
            not-found-content="请先在下方添加模型"
            @update:value="(v: unknown) => update(index, { models: Array.isArray(v) ? v.map(String) : [], modelsInvalid: false })" />
        </div>
        <div v-if="errors[index] && (showErrors || key.modelsInvalid || key.models.some(m => !modelNames.includes(m)))" class="key-error" role="alert">{{ errors[index] }}</div>
        <div v-else-if="key.no_auth && key.api_key_hint" class="key-warning">保存后将清除这把密钥的 API Key</div>
        <div v-if="key.cooldown_ms" class="key-warning">加载时冷却剩余 {{ Math.ceil(key.cooldown_ms / 1000) }} 秒</div>
      </div>
    </div>
  </section>
</template>

<style scoped>
.key-editor { min-width: 0; container-type: inline-size; }
.key-heading, .key-actions, .key-auth { display: flex; align-items: center; gap: 8px; }
.key-heading { min-height: 32px; margin-bottom: 8px; }
.key-heading h3 { margin: 0; color: var(--color-text); font-size: var(--font-size-panel); font-weight: 600; }
.key-count, .key-help, .key-actions, .key-auth { font-size: var(--font-size-sm); color: var(--color-text-secondary); }
.key-count { font-variant-numeric: tabular-nums; }
.key-help { cursor: help; }
.add-key { margin-left: auto; height: 28px; }
.key-rows { border-block: 1px solid color-mix(in srgb, var(--color-border) 70%, transparent); }
.credential { padding-block: 12px; }
.credential + .credential { border-top: 1px solid var(--color-border); }
.key-line { display: grid; gap: 8px 12px; align-items: center; }
.key-main { grid-template-columns: minmax(120px, 1fr) minmax(200px, 1.45fr) 144px 104px; }
.key-config { margin-top: 8px; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); }
.key-line > *, .key-secret { min-width: 0; }
.key-secret { flex: 1; }
.key-auth :deep(.ant-checkbox-wrapper) { flex: none; font-size: var(--font-size-sm); white-space: nowrap; }
.key-actions { justify-content: flex-end; white-space: nowrap; }
.key-protocol, .key-models, .key-priority, .key-main :deep(.ant-input-number-group-wrapper) { width: 100%; }
.key-error, .key-warning { font-size: var(--font-size-sm); margin-top: 4px; overflow-wrap: anywhere; }
.key-error { color: var(--text-red); }
.key-warning { color: var(--color-text-secondary); }
@container (max-width: 660px) {
  .key-main { grid-template-columns: minmax(0, 1fr) 108px; }
  .key-protocol { grid-row: 2; grid-column: 1 / -1; }
  .key-priority { grid-row: 3; }
  .key-actions { grid-column: 2; grid-row: 1; }
  .key-config { grid-template-columns: minmax(0, 1fr); }
  .key-main :deep(.ant-input-number-group-wrapper) { grid-row: 3; grid-column: 1 / -1; }
}
</style>
