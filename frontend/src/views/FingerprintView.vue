<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { onBeforeRouteLeave, useRouter } from 'vue-router'
import { message } from '@/utils/feedback'
import { api } from '@/api/client'
import { FINGERPRINT_MAX_REQUESTS, runFingerprint, type FingerprintResult } from '@/api/fingerprint'
import { protocolLabel, type Channel, type ChannelBinding } from '@/api/types'
import DataState from '@/components/DataState.vue'
import EmptyState from '@/components/EmptyState.vue'
import ChannelOption from '@/components/ChannelOption.vue'
import { channelOption } from '@/utils/channelOption'
import { normaliseKeyDrafts, type ChannelKeyDraft } from '@/components/channelKeys'
import {
  decisionMeta,
  defaultFingerprintKeyId,
  fingerprintKeyLabel,
  fingerprintModelsFor,
  formatModelMapping,
  formatProbability,
  formatScore,
  pickFingerprintModel,
  selectableFingerprintKeys,
  validateFingerprintInput
} from '@/components/fingerprint'
import { fmtTime } from '@/utils/fmtTime'
import { ExperimentOutlined, ReloadOutlined, StopOutlined } from '@ant-design/icons-vue'

type FingerprintChannel = Channel & {
  models?: string[]
  keys?: ChannelKeyDraft[]
}

const router = useRouter()

const loading = ref(false)
const loadError = ref('')
const channels = ref<FingerprintChannel[]>([])

const channelId = ref('')
const keyId = ref(0)
const model = ref('')
// 渠道启用模型绑定：列表接口的 models 只含「至少被一把启用凭据覆盖」的模型
// （model.HasChannelKey），手动选择停用凭据时会漏模型，所以这里按渠道单独取
// GET /channels/:id/models 的启用绑定，再交给 fingerprintModelsFor 按凭据范围过滤。
const bindingModels = ref<string[]>([])
const modelsLoading = ref(false)
const modelsError = ref('')
let modelsSeq = 0

const sortedChannels = computed(() => [...channels.value].sort((a, b) => a.id - b.id))
const channelOptions = computed(() => sortedChannels.value.map((c) => channelOption(c)))
const selectedChannel = computed(
  () => channels.value.find((c) => String(c.id) === channelId.value) || null
)
const selectableKeys = computed(() => selectableFingerprintKeys(selectedChannel.value?.keys || []))
const keyChoices = computed(() =>
  selectableKeys.value.map((k) => ({ value: Number(k.id) || 0, label: fingerprintKeyLabel(k) }))
)
const selectedKey = computed(
  () => selectableKeys.value.find((k) => (Number(k.id) || 0) === keyId.value) || null
)
const availableModels = computed(() =>
  fingerprintModelsFor(
    modelsError.value ? selectedChannel.value?.models || [] : bindingModels.value,
    selectedChannel.value?.keys || [],
    keyId.value
  )
)
const modelChoices = computed(() => availableModels.value.map((m) => ({ value: m, label: m })))

const keyScopeHint = computed(() => {
  const key = selectedKey.value
  if (!key) return ''
  const scope = Array.isArray(key.models) ? key.models.filter(Boolean) : []
  const base = scope.length === 0 ? '覆盖渠道全部启用模型' : `限定 ${scope.length} 个模型`
  return key.enabled === false ? base + '；该凭据已停用，仅用于手动检测' : base
})

const modelHint = computed(() => {
  if (!selectedChannel.value) return '请选择已保存渠道'
  if (!selectableKeys.value.length) return '该渠道没有可用于指纹检测的已保存文本凭据（已排除 embeddings 凭据）'
  if (modelsLoading.value) return '正在读取渠道模型列表…'
  if (keyId.value <= 0) return '请选择已保存凭据'
  if (!availableModels.value.length) return '该凭据范围内没有启用中的对外模型，请先调整渠道白名单或密钥范围'
  if (modelsError.value) return '读取渠道模型列表失败，已退回渠道列表中的启用模型：' + modelsError.value
  return ''
})

/** 拉取指定渠道的启用模型绑定；过期响应（切换渠道/刷新/再次拉取）直接丢弃 */
async function loadChannelModels(channel: FingerprintChannel | null) {
  const seq = ++modelsSeq
  modelsError.value = ''
  bindingModels.value = []
  if (!channel) {
    modelsLoading.value = false
    return
  }
  modelsLoading.value = true
  try {
    const res = await api.get<{ items: ChannelBinding[] }>(`/channels/${channel.id}/models`)
    if (seq !== modelsSeq) return
    const names: string[] = []
    const seen = new Set<string>()
    for (const b of res.items || []) {
      if (b.enabled === false) continue
      const name = String(b.public_name ?? '').trim()
      if (!name || seen.has(name)) continue
      seen.add(name)
      names.push(name)
    }
    bindingModels.value = names
    model.value = pickFingerprintModel(availableModels.value, model.value)
  } catch (e: any) {
    if (seq !== modelsSeq) return
    modelsError.value = e?.message || '加载失败'
    // 退回列表接口的 models（可能缺少仅归属停用凭据的模型），至少让可用模型能继续选择
    bindingModels.value = []
    model.value = pickFingerprintModel(availableModels.value, model.value)
  } finally {
    if (seq === modelsSeq) modelsLoading.value = false
  }
}

/** 载入后校正选择：优先保留仍然有效的渠道/凭据/模型，否则选第一条可用渠道与默认凭据 */
function syncSelection() {
  const list = sortedChannels.value
  if (!list.length) {
    channelId.value = ''
    keyId.value = 0
    model.value = ''
    void loadChannelModels(null)
    return
  }
  let target = list.find((c) => String(c.id) === channelId.value)
  if (!target) {
    target =
      list.find((c) => {
        const defaultKey = defaultFingerprintKeyId(c.keys || [])
        return defaultKey > 0 && fingerprintModelsFor(c.models || [], c.keys || [], defaultKey).length > 0
      }) || list[0]
  }
  channelId.value = String(target.id)
  const keyStillValid = selectableFingerprintKeys(target.keys || []).some(
    (k) => (Number(k.id) || 0) === keyId.value
  )
  keyId.value = keyStillValid ? keyId.value : defaultFingerprintKeyId(target.keys || [])
  void loadChannelModels(target)
}

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const res = await api.get<{ items: FingerprintChannel[] }>('/channels')
    channels.value = (res.items || []).map((ch) => ({
      ...ch,
      models: Array.isArray(ch.models) ? ch.models : [],
      keys: normaliseKeyDrafts(ch.keys || [])
    }))
    syncSelection()
  } catch (e: any) {
    loadError.value = e?.message || '加载失败'
    message.error(loadError.value)
  } finally {
    loading.value = false
  }
}

function onChannelChange(value: unknown) {
  if (running.value) return
  channelId.value = String(value ?? '')
  keyId.value = defaultFingerprintKeyId(selectedChannel.value?.keys || [])
  model.value = ''
  void loadChannelModels(selectedChannel.value)
}

function onKeyChange(value: unknown) {
  if (running.value) return
  keyId.value = Number(value) || 0
  model.value = pickFingerprintModel(availableModels.value, model.value)
}

function onModelChange(value: unknown) {
  if (running.value) return
  model.value = String(value ?? '')
}

function goChannels() {
  router.push('/console/channels')
}

// ---- 执行状态：防重复提交、防过期结果、可取消与离页取消 ----
const running = ref(false)
const result = ref<FingerprintResult | null>(null)
const runError = ref('')
const cancelled = ref(false)
let abortCtrl: AbortController | null = null
let runSeq = 0
let disposed = false

const canStart = computed(
  () =>
    !running.value &&
    !modelsLoading.value &&
    validateFingerprintInput({
      channelId: selectedChannel.value?.id,
      keyId: keyId.value,
      model: model.value
    }) === '' &&
    availableModels.value.includes(model.value)
)

async function start() {
  if (running.value) return
  const ch = selectedChannel.value
  const inputError = validateFingerprintInput({
    channelId: ch?.id,
    keyId: keyId.value,
    model: model.value
  })
  if (inputError) {
    message.warning(inputError)
    return
  }
  if (modelsLoading.value) return
  if (!ch || !availableModels.value.includes(model.value)) {
    message.warning('所选模型不在该凭据的启用模型范围内')
    return
  }
  const seq = ++runSeq
  const ctrl = new AbortController()
  abortCtrl = ctrl
  running.value = true
  result.value = null
  runError.value = ''
  cancelled.value = false
  try {
    const res = await runFingerprint(
      ch.id,
      { model: model.value.trim(), key_id: keyId.value },
      { signal: ctrl.signal }
    )
    // 已被取消/离页/新一轮覆盖：晚到的响应不能再写回界面
    if (seq !== runSeq || disposed) return
    result.value = res
  } catch (e: any) {
    if (seq !== runSeq || disposed) return
    runError.value = e?.message || '指纹检测失败'
    message.error(runError.value)
  } finally {
    if (seq === runSeq) {
      running.value = false
      if (abortCtrl === ctrl) abortCtrl = null
    }
  }
}

/** 手动取消：立即作废旧 runSeq 并显示取消态，任何晚到的成功/失败结果都会被忽略 */
function cancel() {
  if (!running.value) return
  runSeq++
  running.value = false
  cancelled.value = true
  if (abortCtrl) {
    const ctrl = abortCtrl
    abortCtrl = null
    ctrl.abort()
  }
}

/** 取消在途请求并作废任何晚到的结果（离页与卸载都走这里） */
function cancelOnLeave() {
  runSeq++
  if (abortCtrl) {
    const ctrl = abortCtrl
    abortCtrl = null
    ctrl.abort()
  }
  running.value = false
}

onBeforeRouteLeave(() => {
  cancelOnLeave()
  return true
})

onBeforeUnmount(() => {
  disposed = true
  cancelOnLeave()
})

const resultDecision = computed(() => decisionMeta(result.value?.decision))
const resultContext = computed(() => {
  const r = result.value
  if (!r) return { channel: '', key: '' }
  const ch = channels.value.find((c) => c.id === r.channel_id)
  const key = (ch?.keys || []).find((k) => (Number(k.id) || 0) === r.key_id)
  return {
    channel: ch?.name || '渠道 #' + r.channel_id,
    key: key?.name || '凭据 #' + r.key_id
  }
})

onMounted(load)
</script>

<template>
  <div class="manage-container fp-page">
    <DataState
      :loading="loading"
      :error="loadError"
      :has-data="channels.length > 0"
      :empty="!loading && !loadError && channels.length === 0"
      empty-text="还没有配置渠道"
      title="加载渠道失败"
      @retry="load"
    >
      <template #action>
        <a-button type="primary" @click="goChannels">前往渠道管理</a-button>
      </template>

      <section class="panel fp-config">
        <div class="fp-head">
          <div>
            <h2 class="section-title">指纹检测</h2>
            <p class="fp-intro">选择已保存渠道、凭据及其范围内的启用对外模型，发起一轮模型指纹检测。</p>
          </div>
          <a-button
            :loading="loading"
            :disabled="running"
            aria-label="刷新渠道"
            title="刷新渠道"
            @click="load"
          >
            <ReloadOutlined /> 刷新渠道
          </a-button>
        </div>

        <div class="fp-form">
          <div class="fp-field">
            <label class="fp-label" for="fp-channel">渠道</label>
            <a-select
              id="fp-channel"
              :value="channelId || undefined"
              :options="channelOptions"
              :disabled="running || loading"
              placeholder="选择已保存渠道"
              show-search
              option-filter-prop="label"
              aria-label="选择渠道"
              @update:value="onChannelChange"
            >
              <template #option="opt"><ChannelOption :option="opt" /></template>
              <template #optionLabel="opt"><ChannelOption :option="opt" /></template>
            </a-select>
          </div>
          <div class="fp-field">
            <label class="fp-label" for="fp-key">凭据</label>
            <a-select
              id="fp-key"
              :value="keyId > 0 ? keyId : undefined"
              :options="keyChoices"
              :disabled="running || loading || !keyChoices.length"
              placeholder="选择已保存凭据"
              aria-label="选择已保存凭据"
              @update:value="onKeyChange"
            />
            <div v-if="keyScopeHint" class="fp-hint">{{ keyScopeHint }}</div>
          </div>
          <div class="fp-field">
            <label class="fp-label" for="fp-model">对外模型</label>
            <a-select
              id="fp-model"
              :value="model || undefined"
              :options="modelChoices"
              :disabled="running || loading || modelsLoading || !modelChoices.length"
              :loading="modelsLoading"
              placeholder="选择该凭据范围内的启用模型"
              show-search
              aria-label="选择对外模型"
              @update:value="onModelChange"
            />
            <div v-if="modelHint" class="fp-hint fp-warn">{{ modelHint }}</div>
          </div>
        </div>

        <div class="fp-actions">
          <a-button type="primary" :loading="running" :disabled="!canStart" @click="start">
            <ExperimentOutlined /> 开始检测
          </a-button>
          <a-button v-if="running" danger @click="cancel">
            <StopOutlined /> 取消检测
          </a-button>
          <span v-if="running" class="fp-hint" role="status">正在采样并评分…</span>
        </div>
        <p class="fp-quota-note">
          检测最多发起 {{ FINGERPRINT_MAX_REQUESTS }} 次真实请求，会使用所选渠道额度；候选排名来自参考库相似度，仅供参考。
        </p>
      </section>

      <a-alert
        v-if="runError"
        class="fp-state-alert"
        type="error"
        show-icon
        :message="runError"
      />
      <a-alert
        v-else-if="cancelled && !running"
        class="fp-state-alert"
        type="info"
        show-icon
        message="已取消本次指纹检测，未产生结果。"
      />

      <section v-if="result" class="panel fp-result" aria-label="指纹检测结果">
        <div class="fp-result-head">
          <div>
            <h2 class="section-title">检测结果</h2>
            <div class="fp-result-sub">{{ resultContext.channel }} · {{ resultContext.key }}</div>
          </div>
          <a-tag :color="resultDecision.tagColor">{{ resultDecision.label }}</a-tag>
        </div>
        <p class="fp-decision-desc">{{ resultDecision.description }}</p>

        <h3 class="fp-subtitle">候选模型</h3>
        <ol v-if="result.candidates && result.candidates.length" class="fp-candidate-list">
          <li
            v-for="(c, idx) in result.candidates"
            :key="c.model + '-' + idx"
            class="fp-card fp-candidate"
          >
            <span class="fp-rank" aria-hidden="true">{{ idx + 1 }}</span>
            <div class="fp-cand-main">
              <div class="fp-cand-name">{{ c.display_name || c.model }}</div>
              <div v-if="c.display_name && c.display_name !== c.model" class="fp-cand-model fp-mono">
                {{ c.model }}
              </div>
            </div>
            <div class="fp-cand-metrics">
              <span class="fp-metric" title="参考库内闭集校准概率（可为空）">
                概率 <strong>{{ formatProbability(c.probability) }}</strong>
              </span>
              <span class="fp-metric">原始分 <strong>{{ formatScore(c.score) }}</strong></span>
            </div>
          </li>
        </ol>
        <EmptyState v-else size="sm" text="参考库没有给出候选模型" />

        <dl class="fp-meta-grid">
          <div class="fp-meta-item">
            <dt>模型映射</dt>
            <dd class="fp-mono">{{ formatModelMapping(result.model, result.upstream_model) }}</dd>
          </div>
          <div class="fp-meta-item">
            <dt>上游协议</dt>
            <dd>{{ protocolLabel(result.protocol) || result.protocol || '—' }}</dd>
          </div>
          <div class="fp-meta-item">
            <dt>参考库版本</dt>
            <dd :title="result.reference_built_at">{{ fmtTime(result.reference_built_at) }}</dd>
          </div>
          <div class="fp-meta-item">
            <dt>使用样本</dt>
            <dd>{{ result.used_samples }} 个已接受 / 共 {{ result.samples?.length || 0 }} 个样本</dd>
          </div>
        </dl>

        <h3 class="fp-subtitle">样本明细</h3>
        <ul v-if="result.samples && result.samples.length" class="fp-sample-list">
          <li
            v-for="(s, idx) in result.samples"
            :key="idx"
            class="fp-card fp-sample"
            :class="{ 'is-fail': !s.accepted }"
          >
            <div class="fp-sample-head">
              <span class="fp-sample-index">样本 {{ idx + 1 }}</span>
              <a-tag :color="s.accepted ? 'green' : 'red'">
                {{ s.accepted ? '已接受' : '未接受' }}
              </a-tag>
              <span class="fp-hint">解析 {{ s.parsed_numbers }} 个 / 期望 {{ s.expected_count }} 个数字</span>
            </div>
            <div v-if="!s.accepted" class="fp-sample-error">
              失败原因：{{ s.error || '未说明原因' }}
            </div>
          </li>
        </ul>
        <div v-else class="fp-hint">没有样本记录。</div>
      </section>

      <section v-else-if="!running && !runError && !cancelled" class="panel fp-placeholder">
        <EmptyState size="sm" text="尚未开始指纹检测" />
      </section>
    </DataState>
  </div>
</template>

<style scoped>
.fp-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--gap);
  flex-wrap: wrap;
  margin-bottom: var(--gap);
}
.fp-head .section-title,
.fp-result-head .section-title {
  margin: 0 0 4px;
}
.fp-intro {
  margin: 0;
  max-width: 720px;
  color: var(--color-text-secondary);
  font-size: var(--font-size-md);
  line-height: 1.5;
}
.fp-form {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(220px, 100%), 1fr));
  gap: 12px;
  align-items: start;
}
.fp-field {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
}
.fp-label {
  color: var(--color-text);
  font-size: var(--font-size-md);
  font-weight: 600;
}
.fp-hint {
  color: var(--color-text-secondary);
  font-size: var(--font-size-sm);
  line-height: 1.4;
  overflow-wrap: anywhere;
}
.fp-warn {
  color: var(--text-amber);
}
.fp-actions {
  display: flex;
  align-items: center;
  gap: var(--gap);
  flex-wrap: wrap;
  margin-top: 12px;
}
.fp-quota-note {
  margin: 10px 0 0;
  color: var(--color-text-secondary);
  font-size: var(--font-size-sm);
  line-height: 1.5;
}
.fp-state-alert {
  margin-bottom: var(--gap);
}
.fp-result-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--gap);
  margin-bottom: 4px;
}
.fp-result-sub,
.fp-decision-desc {
  color: var(--color-text-secondary);
  font-size: var(--font-size-md);
  line-height: 1.5;
  overflow-wrap: anywhere;
}
.fp-decision-desc {
  margin: 0 0 8px;
}
.fp-meta-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(200px, 100%), 1fr));
  gap: 8px 12px;
  margin: 12px 0;
}
.fp-card,
.fp-meta-item {
  min-width: 0;
  padding: 8px 10px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-bg) 45%, var(--color-fg));
}
.fp-card {
  background: color-mix(in oklab, var(--color-bg) 35%, var(--color-fg));
}
.fp-meta-item dt {
  margin-bottom: 4px;
  color: var(--color-text-secondary);
  font-size: var(--font-size-sm);
}
.fp-meta-item dd {
  margin: 0;
  color: var(--color-text);
  font-size: var(--font-size-panel);
  overflow-wrap: anywhere;
}
.fp-mono {
  font-family: var(--font-family-mono);
}
.fp-subtitle {
  margin: 12px 0 8px;
  color: var(--color-text);
  font-size: var(--font-size-panel);
  font-weight: 600;
}
.fp-candidate-list,
.fp-sample-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.fp-candidate {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}
.fp-rank {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 24px;
  height: 24px;
  flex: 0 0 24px;
  border-radius: var(--radius-pill);
  background: color-mix(in oklab, var(--color-primary) 16%, transparent);
  color: var(--text-primary-ink);
  font-size: var(--font-size-sm);
  font-weight: 700;
}
.fp-cand-main {
  flex: 1 1 160px;
  min-width: 0;
}
.fp-cand-name {
  color: var(--color-text);
  font-size: var(--font-size-panel);
  font-weight: 600;
  overflow-wrap: anywhere;
}
.fp-cand-model {
  color: var(--color-text-secondary);
  font-size: var(--font-size-sm);
  overflow-wrap: anywhere;
}
.fp-cand-metrics {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}
.fp-metric {
  color: var(--color-text-secondary);
  font-size: var(--font-size-sm);
  white-space: nowrap;
}
.fp-metric strong {
  color: var(--color-text);
  font-weight: 600;
}
.fp-sample {
  border-left: 3px solid var(--color-green);
}
.fp-sample.is-fail {
  border-left-color: var(--color-red);
}
.fp-sample-head {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.fp-sample-index {
  color: var(--color-text);
  font-size: var(--font-size-md);
  font-weight: 600;
}
.fp-sample-error {
  margin-top: 4px;
  color: var(--text-red);
  font-size: var(--font-size-sm);
  line-height: 1.4;
  overflow-wrap: anywhere;
}
@media (max-width: 640px) {
  .fp-head,
  .fp-result-head {
    flex-direction: column;
    align-items: stretch;
  }
  .fp-cand-metrics {
    width: 100%;
  }
}
</style>
