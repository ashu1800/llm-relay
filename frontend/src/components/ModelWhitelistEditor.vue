<script lang="ts">
import type { ChannelRate } from './ChannelRateEditor.vue'
import type { ModelScopeRow } from './channelKeys'

// WhitelistRow 是渠道模型白名单里的一行：客户端请求 public_name，
// 转发时替换成 upstream_name（留空则同名）。
//
// scope_uids 是表单本地字段（不提交后端）：记录这一行是通过哪把密钥
// 「从上游获取」添加的。保存时按它生成每把密钥的 models 范围。
//
// 2026-10-27：单价来自随版本发布的内置美元目录，渠道只保留倍率与时段规则。
// 这一行只保留**渠道倍率**与时段规则 —— 它们表达「这条渠道比标价贵/便宜
// 多少」，与「某个模型值多少钱」是两个问题。
// 倍率字段用 Partial：老数据与「还没配倍率」的行都不带这些字段。
export interface WhitelistRow extends Partial<ChannelRate>, ModelScopeRow {
  public_name: string
  upstream_name: string
  enabled: boolean
}
</script>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { message } from '@/utils/feedback'
import { PlusOutlined, DeleteOutlined, DollarOutlined, UndoOutlined, CloudDownloadOutlined } from '@ant-design/icons-vue'
import { modalWidth } from '@/utils/modalWidth'
import ChannelRateEditor, { emptyRate, hasRate, rateSummary } from './ChannelRateEditor.vue'
import { api } from '@/api/client'
import { type ChannelKeyDraft, planModelDiscover } from './channelKeys'

// 这是纯展示型编辑器：数据的保存方式由父组件决定 ——
// 建/改渠道时随渠道一起提交。
// 白名单是模型在系统里的唯一登记处，所以这里不做「先建模型再绑定」的两步操作。
const props = defineProps<{
  items: WhitelistRow[]
  channelId?: number
  /** 渠道表单里的多密钥草稿：探测必须选具体凭据，不能隐式取第一把 */
  keys?: ChannelKeyDraft[]
  /** 表单里的上游连接参数（POST /channels/models/discover 用；协议取所选密钥自己的 protocol） */
  discoverConfig?: {
    base_url: string
    proxy_id: number
  }
  /** 已保存渠道且地址/协议/代理未改（GET ?key_id= 保存凭据的前提） */
  savedConfigUnchanged?: boolean
}>()
const emit = defineEmits<{
  (e: 'update:items', v: WhitelistRow[]): void
  /** 从上游获取并添加模型后，把第 keyIndex 把密钥限定为显式模型范围 */
  (e: 'restrict-key', keyIndex: number): void
}>()

const fetchOpen = ref(false)
const fetchLoading = ref(false)
const upstreamModels = ref<string[]>([])
const selectedUpstreamModels = ref<string[]>([])
const selectedKeyIndex = ref(0)
const discoveredKeyNote = ref('')

const existingUpstreamModels = computed(() => {
  const names = new Set<string>()
  for (const row of props.items || []) {
    const name = String(row.public_name ?? '').trim()
    if (name) names.add(name)
  }
  return names
})
const selectedUpstreamSet = computed(() => new Set(selectedUpstreamModels.value))
const newUpstreamCount = computed(() => upstreamModels.value.filter((name) => !existingUpstreamModels.value.has(name)).length)

function isUpstreamExisting(name: string): boolean {
  return existingUpstreamModels.value.has(name)
}

function isUpstreamChecked(name: string): boolean {
  return isUpstreamExisting(name) || selectedUpstreamSet.value.has(name)
}

function toggleFetchedModel(name: string, checked: boolean) {
  if (isUpstreamExisting(name)) return
  if (checked) {
    selectedUpstreamModels.value = [...new Set([...selectedUpstreamModels.value, name])]
  } else {
    selectedUpstreamModels.value = selectedUpstreamModels.value.filter((item) => item !== name)
  }
}

function selectAllNewModels() {
  selectedUpstreamModels.value = upstreamModels.value.filter((name) => !existingUpstreamModels.value.has(name))
}

function clearSelectedModels() {
  selectedUpstreamModels.value = []
}

// 当前工具栏「选择探测密钥」选中的那把密钥下标；没有密钥时为 -1。
function currentKeyIndex(): number {
  const keys = props.keys || []
  if (!keys.length) return -1
  return Math.min(Math.max(selectedKeyIndex.value, 0), keys.length - 1)
}

// 手动添加的行归属当前选中的密钥（单密钥渠道即那把唯一的密钥）。
function currentKeyUid(): string {
  const idx = currentKeyIndex()
  return idx >= 0 ? (props.keys || [])[idx].uid : ''
}

const keyChoices = computed(() => (props.keys || []).map((k, i) => ({
  value: i,
  label: keyChoiceLabel(k, i)
})))

// 探测密钥下拉只显示密钥名称，不展示协议类型。
function keyChoiceLabel(k: ChannelKeyDraft, index: number): string {
  return (k.name || '').trim() || `密钥 ${index + 1}`
}

watch(
  () => (props.keys || []).length,
  (len) => {
    if (selectedKeyIndex.value >= len) selectedKeyIndex.value = len > 0 ? len - 1 : 0
  }
)

async function openFetchModels() {
  const keys = props.keys || []
  const idx = Math.min(selectedKeyIndex.value, keys.length - 1)
  const key = idx >= 0 ? keys[idx] : null
  const cfg = props.discoverConfig
  const plan = planModelDiscover({
    channelId: props.channelId || 0,
    matchSaved: !!props.savedConfigUnchanged,
    config: cfg ? { base_url: cfg.base_url, proxy_id: cfg.proxy_id || 0 } : null,
    key
  })
  if (plan.kind === 'error') {
    message.warning(plan.message || '无法获取上游模型列表')
    return
  }
  fetchLoading.value = true
  try {
    const res = plan.kind === 'saved'
      ? await api.get<{ models: string[] }>(`/channels/${props.channelId}/models/discover?key_id=${plan.keyId}`)
      : await api.post<{ models: string[] }>('/channels/models/discover', plan.payload)
    const names = Array.from(new Set((res.models || []).map((name) => String(name ?? '').trim()).filter(Boolean)))
    upstreamModels.value = names
    // 已添加的模型只用于展示（预勾选并禁用）；未添加的模型默认全部预勾选，用户可取消不想添加的。
    selectedUpstreamModels.value = names.filter((name) => !existingUpstreamModels.value.has(name))
    discoveredKeyNote.value = key ? '本次按密钥「' + ((key.name || '').trim() || '未命名') + '」获取' : ''
    fetchOpen.value = true
    if (!names.length) message.info('上游没有返回任何模型')
    else if (!selectedUpstreamModels.value.length) message.info('上游返回的模型都已添加')
  } catch (e: any) {
    message.error(e.message || '获取上游模型列表失败')
  } finally {
    fetchLoading.value = false
  }
}

function addFetchedModels() {
  const additions = selectedUpstreamModels.value.filter((name) => !existingUpstreamModels.value.has(name))
  if (!additions.length) {
    message.info('没有选择新的模型')
    return
  }
  const idx = currentKeyIndex()
  const key = idx >= 0 ? (props.keys || [])[idx] : null
  update([
    ...props.items,
    ...additions.map((name) => ({
      public_name: name,
      upstream_name: name,
      enabled: true,
      ...emptyRate(),
      // 通过哪把密钥获取并添加，模型范围就归属哪把密钥
      scope_uids: key ? [key.uid] : []
    }))
  ])
  if (key) emit('restrict-key', idx)
  fetchOpen.value = false
  message.success(`已添加 ${additions.length} 个模型`)
}

function update(next: WhitelistRow[]) {
  emit('update:items', next)
}

// 定价弹窗：一次只开一行，记录是哪一行
const priceOpen = ref(false)
const priceIndex = ref(-1)
const priceRow = computed(() => (priceIndex.value >= 0 ? props.items[priceIndex.value] : null))

function openPrice(index: number) {
  const row = props.items[index]
  if (!row.public_name.trim()) {
    message.warning('先填上对外模型名，再设置这条渠道的倍率')
    return
  }
  priceIndex.value = index
  priceOpen.value = true
}

function saveRate(cfg: ChannelRate) {
  const next = props.items.map((row, i) => (i === priceIndex.value ? { ...row, ...cfg } : row))
  update(next)
}

function addRow() {
  const uid = currentKeyUid()
  update([
    ...props.items,
    { public_name: '', upstream_name: '', enabled: true, ...emptyRate(), scope_uids: uid ? [uid] : [] }
  ])
}

/**
 * 删掉一行 + 3 秒内可撤销（2026-10-11）。
 *
 * 这一行的内容可能包含刚手工录入的一整组时段倍率规则，删掉之后没有任何地方
 * 能找回。3 秒撤销的窗口覆盖「手滑点错」，又不会让错误一直挂着。
 * 撤销恢复的是整行快照，并按原下标插回 —— 白名单的顺序就是列表顺序。
 */
function removeRow(index: number) {
  const removed = props.items[index]
  if (!removed) return
  const next = [...props.items]
  next.splice(index, 1)
  update(next)
  undoRow.value = { index, row: removed }
  if (undoTimer) window.clearTimeout(undoTimer)
  undoTimer = window.setTimeout(() => {
    undoRow.value = null
    undoTimer = 0
  }, UNDO_MS)
}

/** 撤销入口的显示状态；null = 当前没有可撤销的删除 */
const undoRow = ref<{ index: number; row: WhitelistRow } | null>(null)
let undoTimer = 0
const UNDO_MS = 3000

function undoRemove() {
  const u = undoRow.value
  if (!u) return
  const next = [...props.items]
  // 原下标可能已经越界（期间又删了几行），夹回合法范围而不是丢弃
  next.splice(Math.min(u.index, next.length), 0, u.row)
  update(next)
  undoRow.value = null
  if (undoTimer) {
    window.clearTimeout(undoTimer)
    undoTimer = 0
  }
}

onBeforeUnmount(() => {
  if (undoTimer) window.clearTimeout(undoTimer)
})

function setField(index: number, field: 'public_name' | 'upstream_name', value: string) {
  const next = props.items.map((row, i) => {
    if (i !== index) return row
    // 首次给空行填模型名（新建渠道的初始空行等）默认归到当前选中的密钥：
    // 否则在显式范围密钥下新行没有任何密钥覆盖，保存后不可路由。
    // 已有行改名保持原归属，不借此把模型扩给别的密钥。
    if (field === 'public_name' && value.trim() && !row.public_name.trim() && !(row.scope_uids || []).length) {
      const uid = currentKeyUid()
      if (uid) return { ...row, [field]: value, scope_uids: [uid] }
    }
    return { ...row, [field]: value }
  })
  update(next)
}

// 倍率胶囊的悬停说明：胶囊本身宽度有限，带时段规则的摘要会被省略号截掉，
// 完整内容在这里给出，同时说清点下去会发生什么。
function priceTip(row: WhitelistRow) {
  return hasRate(row)
    ? '渠道倍率 ' + rateSummary(row) + ' · 点击修改'
    : '按内置模型标价计费（倍率 1）· 点击设置渠道倍率'
}

function toggleRow(index: number, value: boolean) {
  const next = props.items.map((row, i) => (i === index ? { ...row, enabled: value } : row))
  update(next)
}
</script>

<template>
  <div class="wl-editor">
    <div class="wl-bar">
      <div class="wl-title-group">
        <span class="wl-title" title="只有登记在这里的模型才会被路由到这条渠道">模型列表</span>
        <span class="wl-count">{{ items.length }} 个模型</span>
      </div>
      <div class="wl-tools">
        <span v-if="(keys || []).length > 1" class="wl-key-pick" title="多密钥渠道从上游探测模型时使用的凭据">
          <a-select
            v-model:value="selectedKeyIndex"
            size="small"
            :options="keyChoices"
            placeholder="选择探测密钥"
            aria-label="模型探测使用的密钥"
            style="width: 100%"
          />
        </span>
        <a-button
          v-if="channelId || discoverConfig"
          class="wl-tool-btn"
          size="small"
          :loading="fetchLoading"
          @click="openFetchModels"
        ><CloudDownloadOutlined aria-hidden="true" /> 从上游获取</a-button>
      </div>
    </div>

    <div v-if="items.length" class="wl-table">
      <div class="wl-head">
        <span title="客户端请求时用的名字。写错这里是最常见的 502 原因。">对外模型名</span>
        <span title="转发给上游时替换成的名字；留空表示与对外名相同。">上游模型名</span>
        <span title="渠道倍率（相对模型标价）；点击右侧胶囊可改。">倍率</span>
        <span class="wl-center" title="停用后这条模型不再被路由">启用</span>
        <span></span>
      </div>
      <div v-for="(row, index) in items" :key="index" class="wl-row">
        <a-input
          class="wl-in-public"
          size="small"
          :value="row.public_name"
          placeholder="deepseek-chat"
          :aria-label="`第 ${index + 1} 行的对外模型名`"
          @update:value="(v: string) => setField(index, 'public_name', v)"
        />
        <a-input
          class="wl-in-upstream"
          size="small"
          :value="row.upstream_name"
          :placeholder="row.public_name || '同上'"
          :aria-label="`第 ${index + 1} 行的上游模型名，留空表示与对外名相同`"
          @update:value="(v: string) => setField(index, 'upstream_name', v)"
        />
        <span class="wl-price">
          <a-tooltip :title="priceTip(row)">
            <button
              type="button"
              class="price-pill"
              :class="{ unset: !hasRate(row) }"
              @click="openPrice(index)"
            >
              <DollarOutlined aria-hidden="true" />
              <span class="price-text">{{ rateSummary(row) }}</span>
            </button>
          </a-tooltip>
        </span>
        <span class="wl-center wl-cell-enabled">
          <a-switch
            :checked="row.enabled"
            size="small"
            :aria-label="`第 ${index + 1} 行是否启用`"
            @change="(v: any) => toggleRow(index, !!v)"
          />
        </span>
        <span class="wl-center wl-cell-del">
          <button
            type="button"
            class="wl-del"
            :aria-label="`删除第 ${index + 1} 行${row.public_name ? ' ' + row.public_name : ''}`"
            title="删除这一条"
            @click="removeRow(index)"
          >
            <DeleteOutlined aria-hidden="true" />
          </button>
        </span>
      </div>
    </div>
    <div v-if="!items.length" class="wl-empty">
      还没有模型，添加后才会路由到这条渠道
    </div>

    <div class="wl-foot">
      <button type="button" class="wl-add" @click="addRow">
        <PlusOutlined aria-hidden="true" /> 添加模型
      </button>
      <button v-if="undoRow" type="button" class="wl-undo" role="status" @click="undoRemove">
        <UndoOutlined aria-hidden="true" />
        已删除「{{ undoRow.row.public_name || '未命名' }}」，撤销
      </button>
    </div>

    <ChannelRateEditor
      v-model:open="priceOpen"
      :model-name="priceRow?.public_name || ''"
      :value="priceRow"
      @save="saveRate"
    />

    <a-modal v-model:open="fetchOpen" title="从上游获取模型" :width="modalWidth(560)" centered :ok-text="'添加所选'" @ok="addFetchedModels">
      <div class="field-hint fetch-hint">
        {{ discoveredKeyNote ? discoveredKeyNote + '。' : '' }}列表展示上游返回的全部模型：已添加的模型预勾选并标记，未添加的模型默认预勾选，取消勾选后不会添加；添加时对外模型名与上游模型名都会填入模型 ID。
      </div>
      <div class="fetch-tools">
        <span class="fetch-summary">已添加 {{ existingUpstreamModels.size }} 个 · 可添加 {{ newUpstreamCount }} 个 · 已勾选新增 {{ selectedUpstreamModels.length }} 个</span>
        <a-button type="link" size="small" :disabled="!newUpstreamCount" @click="selectAllNewModels">全选未添加</a-button>
        <a-button type="link" size="small" :disabled="!selectedUpstreamModels.length" @click="clearSelectedModels">清空勾选</a-button>
      </div>
      <div class="fetch-list" role="group" aria-label="上游模型列表">
        <div
          v-for="name in upstreamModels"
          :key="name"
          class="fetch-row"
          :class="{ 'is-added': isUpstreamExisting(name) }"
        >
          <a-checkbox
            :checked="isUpstreamChecked(name)"
            :disabled="isUpstreamExisting(name)"
            @update:checked="(checked: boolean) => toggleFetchedModel(name, checked)"
          >
            <span class="fetch-name">{{ name }}</span>
          </a-checkbox>
          <span v-if="isUpstreamExisting(name)" class="fetch-badge">已添加</span>
        </div>
        <div v-if="!upstreamModels.length" class="wl-empty">上游没有返回任何模型</div>
      </div>
    </a-modal>
  </div>
</template>

<style scoped>
/* 全宽模型列表：860px 弹窗内可用内容宽约 770px。列宽模板只写在这里一处，
   表头与数据行共用；minmax(0, 1fr) 避免内容最小宽度把列撑开。 */
.wl-editor {
  --wl-cols: minmax(0, 1fr) minmax(0, 1fr) 112px 48px 28px;
  --wl-gap: 8px;
  width: 100%;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.wl-bar {
  min-height: 32px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
  min-width: 0;
}
.wl-title-group { display: flex; align-items: baseline; gap: 8px; min-width: 0; }
.wl-title {
  font-size: var(--font-size-panel);
  font-weight: 600;
  line-height: 1.2;
  color: var(--color-text);
}
.wl-count {
  font-size: var(--font-size-sm);
  color: var(--color-text-secondary);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.wl-tools { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; min-width: 0; }
.wl-tool-btn { height: 28px; }
.wl-key-pick { width: 156px; min-width: 0; }

/* ---- 表格：整宽，标签与列内控件同一起点 ---- */
.wl-table { display: flex; flex-direction: column; min-width: 0; }
.wl-head,
.wl-row {
  display: grid;
  grid-template-columns: var(--wl-cols);
  gap: var(--wl-gap);
  align-items: center;
  min-width: 0;
  padding-left: 0;
  padding-right: 0;
}
.wl-head {
  padding-bottom: 8px;
  border-bottom: 1px solid var(--color-border);
  font-size: var(--font-size-sm);
  color: var(--color-text-secondary);
}
.wl-head > span { padding-left: 8px; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.wl-head > .wl-center { padding-left: 0; justify-content: center; }
.wl-row {
  /* 上下 4px：行高约 36px，一屏能看下十几行，同时给删除图标 28px 的点击区 */
  padding-top: 4px;
  padding-bottom: 4px;
  border-radius: var(--radius-control);
  transition: background 0.15s var(--ease-expo);
}
.wl-row + .wl-row {
  /* 行间分隔线用 inset 阴影而不是 border，避免把行撑高 1px */
  box-shadow: inset 0 1px 0 var(--color-border);
}
.wl-row:hover {
  background: color-mix(in oklab, var(--color-text-secondary) 8%, transparent);
}
.wl-row:hover,
.wl-row:hover + .wl-row { box-shadow: none; }

.wl-center { display: flex; justify-content: center; }
.wl-price { min-width: 0; }
.wl-cell-enabled, .wl-cell-del { min-width: 0; }

/* 倍率胶囊：一眼能看出这一条配过倍率没有；高度与行内控件齐平 */
.price-pill {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  max-width: 100%;
  height: var(--size-control-height);
  padding: 0 8px;
  border: 1px solid color-mix(in oklab, var(--color-primary) 30%, transparent);
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-primary) 13%, transparent);
  color: var(--text-primary-ink);
  font-family: var(--font-family-mono);
  font-size: var(--font-size-sm);
  cursor: var(--cursor-hand);
  transition: background 0.15s var(--ease-expo), border-color 0.15s var(--ease-expo);
}
.price-pill:hover {
  background: color-mix(in oklab, var(--color-primary) 20%, transparent);
}
/* 未配倍率用灰底虚线：提示语是「按原价」，不是「这里能点」 */
.price-pill.unset {
  border: 1px dashed var(--color-border);
  background: color-mix(in oklab, var(--color-text-secondary) 12%, transparent);
  color: var(--color-text-secondary);
}
.price-text { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

/* 删除图标按钮：28px 点击区，红色是全站删除语义 */
.wl-del {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 28px;
  height: 28px;
  border: none;
  border-radius: var(--radius-control);
  background: transparent;
  color: var(--text-red);
  cursor: var(--cursor-hand);
  transition: background 0.15s var(--ease-expo);
}
.wl-del:hover { background: color-mix(in oklab, var(--color-red) 14%, transparent); }

.wl-empty {
  padding: 12px;
  border: 1px dashed var(--color-border);
  border-radius: var(--radius-control);
  color: var(--color-text-secondary);
  font-size: var(--font-size-md);
  line-height: 1.6;
}

/* 行底部轻量入口：添加在左、限时撤销在右；同一行基线 */
.wl-foot {
  display: flex;
  align-items: center;
  gap: 8px;
  min-height: 28px;
  min-width: 0;
}
.wl-add {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 28px;
  padding: 0;
  border: none;
  background: none;
  color: var(--text-primary-ink);
  font: inherit;
  font-size: var(--font-size-sm);
  cursor: var(--cursor-hand);
  transition: opacity 0.15s var(--ease-expo);
}
.wl-add:hover { opacity: 0.78; }

.wl-undo {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  margin-left: auto;
  min-height: 28px;
  padding: 0 4px;
  border: none;
  border-bottom: 1px dashed var(--text-amber);
  background: none;
  color: var(--text-amber);
  font: inherit;
  font-size: var(--font-size-sm);
  cursor: var(--cursor-hand);
}
.wl-undo:hover { opacity: 0.8; }

.field-hint { font-size: var(--font-size-sm); color: var(--color-text-secondary); }
.fetch-hint { margin-bottom: 8px; line-height: 1.5; }
.fetch-tools { display: flex; align-items: center; gap: 4px; min-height: 24px; margin-bottom: 8px; flex-wrap: wrap; }
.fetch-summary { margin-right: auto; font-size: var(--font-size-sm); color: var(--color-text-secondary); font-variant-numeric: tabular-nums; }
.fetch-list {
  display: flex;
  flex-direction: column;
  gap: 2px;
  max-height: 320px;
  overflow-y: auto;
  padding: 4px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-control);
}
.fetch-row {
  display: flex;
  align-items: center;
  gap: 8px;
  min-height: 32px;
  padding: 0 8px;
  border-radius: var(--radius-control);
}
.fetch-row:hover { background: color-mix(in oklab, var(--color-text-secondary) 8%, transparent); }
.fetch-row :deep(.ant-checkbox-wrapper) { flex: 1; min-width: 0; align-items: center; }
.fetch-row.is-added :deep(.ant-checkbox-wrapper) { color: var(--color-text-secondary); }
.fetch-name { font-family: var(--font-family-mono); font-size: var(--font-size-sm); overflow-wrap: anywhere; }
.fetch-badge { flex: none; font-size: var(--font-size-sm); color: var(--color-text-secondary); white-space: nowrap; }

/* 窄屏（640 档）：表头让位，行改两列弹性折行；字段仍完整可编辑 */
@media (max-width: 640px) {
  .wl-head { display: none; }
  .wl-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px;
    padding: 8px 0;
  }
  .wl-in-public, .wl-in-upstream { flex: 1 1 150px; min-width: 0; }
  .wl-price { flex: 0 0 104px; }
  .wl-cell-enabled { flex: 0 0 40px; }
  .wl-cell-del { flex: 0 0 28px; }
  .wl-tools { width: 100%; justify-content: flex-end; }
}
</style>
