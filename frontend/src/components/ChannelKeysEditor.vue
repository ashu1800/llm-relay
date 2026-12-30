<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { DeleteOutlined, InfoCircleOutlined, PlusOutlined } from '@ant-design/icons-vue'
import { PROTOCOLS } from '@/api/types'
import { type ChannelKeyDraft, keyDraftErrors, nextKeyDraft } from './channelKeys'

const props = defineProps<{
  modelValue: ChannelKeyDraft[]
  showErrors: boolean
}>()
const emit = defineEmits<{ 'update:modelValue': [ChannelKeyDraft[]] }>()
const keys = computed(() => props.modelValue)
const errors = computed(() => keyDraftErrors(keys.value))
// 每把密钥独立指定协议：下拉只列真实协议，不提供「跟随渠道」选项。
const protocolOptions = PROTOCOLS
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
</script>

<template>
  <section ref="panel" class="key-editor" aria-label="上游密钥">
    <header class="key-heading">
      <h3>上游密钥</h3><span class="key-count">{{ keys.length }}</span>
      <a-tooltip title="每把密钥独立指定自己的上游协议（必填），同渠道可混用不同协议；优先级数字越小越先尝试，相同则按密钥 ID 升序。模型范围由「从上游获取」时用哪把密钥添加决定；未添加过模型的密钥适用于渠道全部模型。">
        <InfoCircleOutlined class="key-help" tabindex="0" aria-label="密钥优先级及协议说明" />
      </a-tooltip>
      <a-button class="add-key" size="small" @click="add"><PlusOutlined />添加密钥</a-button>
    </header>
    <div class="key-rows">
      <div v-for="(key, index) in keys" :key="key.id ? `saved-${key.id}` : `new-${index}`" class="credential">
        <div class="key-line key-main">
          <a-input class="key-name" :value="key.name" placeholder="密钥名称" :aria-label="`密钥 ${index + 1} 名称`"
            @update:value="(v: string) => update(index, { name: v })" />
          <a-select class="key-protocol" :value="key.protocol || undefined" :options="protocolOptions"
            placeholder="请选择协议" :status="!key.protocol && showErrors ? 'error' : undefined"
            :aria-label="`密钥 ${index + 1} 上游协议（必选）`" :dropdown-match-select-width="false"
            @update:value="(v: unknown) => update(index, { protocol: String(v ?? '') })" />
          <a-input-password class="key-secret" :value="key.api_key" autocomplete="new-password"
            :aria-label="`密钥 ${index + 1} API Key`" :name="`upstream-credential-${index}`"
            :placeholder="key.api_key_hint ? `已保存 ${key.api_key_hint}，留空不改` : '输入上游 API Key'"
            @update:value="(v: string) => update(index, { api_key: v })" />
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
        <div v-if="errors[index] && showErrors" class="key-error" role="alert">{{ errors[index] }}</div>
        <div v-if="key.cooldown_ms" class="key-warning">加载时冷却剩余 {{ Math.ceil(key.cooldown_ms / 1000) }} 秒</div>
      </div>
    </div>
  </section>
</template>

<style scoped>
.key-editor { min-width: 0; container-type: inline-size; }
.key-heading, .key-actions { display: flex; align-items: center; gap: 8px; }
.key-heading { min-height: 32px; margin-bottom: 8px; }
.key-heading h3 { margin: 0; color: var(--color-text); font-size: var(--font-size-panel); font-weight: 600; }
.key-count, .key-help, .key-actions { font-size: var(--font-size-sm); color: var(--color-text-secondary); }
.key-count { font-variant-numeric: tabular-nums; }
.key-help { cursor: help; }
.add-key { margin-left: auto; height: 28px; }
.key-rows { border-block: 1px solid color-mix(in srgb, var(--color-border) 70%, transparent); }
.credential { padding-block: 12px; }
.credential + .credential { border-top: 1px solid var(--color-border); }
.key-line { display: grid; gap: 8px 10px; align-items: center; }
/* 名称 / 协议 / API Key / 优先级 / 启用与删除：桌面端单行完整显示。 */
.key-main { grid-template-columns: minmax(110px, 1fr) minmax(145px, 1.2fr) minmax(170px, 1.45fr) 124px auto; }
.key-line > * { min-width: 0; }
.key-actions { justify-content: flex-end; white-space: nowrap; }
.key-name, .key-protocol, .key-secret, .key-priority, .key-main :deep(.ant-input-number-group-wrapper) { width: 100%; }
.key-error, .key-warning { font-size: var(--font-size-sm); margin-top: 4px; overflow-wrap: anywhere; }
.key-error { color: var(--text-red); }
.key-warning { color: var(--color-text-secondary); }
@container (max-width: 700px) {
  .key-main { grid-template-columns: minmax(0, 1fr) 108px; }
  .key-name { grid-column: 1; grid-row: 1; }
  .key-actions { grid-column: 2; grid-row: 1; }
  .key-protocol { grid-column: 1 / -1; grid-row: 2; }
  .key-secret { grid-column: 1 / -1; grid-row: 3; }
  .key-priority { grid-column: 1 / -1; grid-row: 4; }
  .key-main :deep(.ant-input-number-group-wrapper) { grid-column: 1 / -1; grid-row: 4; }
}
</style>
