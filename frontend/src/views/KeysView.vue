<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { message, modal } from '@/utils/feedback'
import { modalWidth } from '@/utils/modalWidth'
import {
  PlusOutlined,
  ReloadOutlined,
  DeleteOutlined,
  CopyOutlined,
  CheckOutlined,
  EditOutlined,
  KeyOutlined,
  StopOutlined,
  PlayCircleOutlined,
  SearchOutlined,
  ArrowLeftOutlined,
  ArrowRightOutlined,
  CloseOutlined,
  InfoCircleOutlined,
  EyeOutlined,
  EyeInvisibleOutlined,
  VerticalAlignTopOutlined,
} from '@ant-design/icons-vue'
import { api } from '@/api/client'
import { useFormValidate } from '@/composables/useFormValidate'
import { useDirtyClose } from '@/composables/useDirtyClose'
import { useCopyFeedback } from '@/composables/useCopyFeedback'
// 本地搜索 + 客户端分页（四张管理表共用，判据在 components/tableTools.ts 有单测）
import { useTableTools } from '@/composables/useTableTools'
// 批量启停（与渠道页共用：顺序执行、失败不中断、汇报失败名单）
import { useBatchToggle } from '@/composables/useBatchToggle'
// 行级操作（启停 / 删除）之后把焦点还给同一行的同一个按钮（见 utils/focusRow）
import { focusRowAction } from '@/utils/focusRow'
import DataState from '@/components/DataState.vue'
import EmptyState from '@/components/EmptyState.vue'
import ModelTag from '@/components/ModelTag.vue'
import { writeClipboard } from '@/utils/clipboard'
import { fmtTime } from '@/utils/fmtTime'

// 表单校验（2026-09-24 UI 审评补）：原来名称的 required 只是个视觉星号，
// 弹窗里失焦没有任何反应，填漏了只得到顶部一句 message
import { AutoComplete } from 'ant-design-vue'
import type { FormInstance, Rule } from 'ant-design-vue/es/form'

import type { APIKey, Channel } from '@/api/types'
import { API_KEY_UPSTREAM_PROTOCOLS, protocolLabel } from '@/api/types'
import { upstreamPinHint, upstreamPinShortLabel } from '@/components/protocolFlow'

const loading = ref(false)
const rows = ref<APIKey[]>([])
// 本地搜索 + 客户端分页（2026-10-11）：接口一次返回全量，所以两件事都在前端做。
// 可搜索的字段 = 这一页所有能一眼看到的文本列（名称、密钥前缀、模型白名单）
// + 模型路由里出现的渠道名（用户会照着「哪些密钥在用某条渠道」来搜）
const {
  q,
  rows: pagedRows,
  pagination,
  total,
  filtered: filteredKeys
} = useTableTools(rows, {
  storageKey: 'keys-page-size',
  searchText: (k) => {
    const routeNames = Object.values(k.model_channels || {})
      .map((ids) => ids.map((id) => channelLabelOf(id)).join(' '))
      .join(' ')
    return [k.name, k.key_prefix, (k.allowed_models || []).join(' '), routeNames, protocolLabel(k.upstream_protocol)].join(' ')
  }
})

// 批量启停（2026-10-11）：作用在**当前筛选结果**上，与渠道页同一套
// （理由见 composables/useBatchToggle.ts 的文件头：勾选列要多占 32px 宽，
//  而这两张表的列宽都已经贴着容器宽了）。
const batch = useBatchToggle<APIKey>({
  noun: '密钥',
  label: (k) => k.name,
  setEnabled: async (k, enabled) => {
    await api.put('/keys/' + k.id, { enabled })
  },
  reload: load
})

/** 停用会让正在使用它的客户端当场收到 401，所以先确认一次（与渠道页一致） */
function confirmBatchDisable() {
  const n = filteredKeys.value.length
  if (!n) return
  // 报真正会改动的条数（见 useBatchToggle.needChange）：筛选结果里已是停用
  // 状态的密钥会被跳过，报总数会让提示与结果对不上
  const willChange = batch.needChange(filteredKeys.value, false).length
  const already = n - willChange
  if (willChange === 0) {
    message.info('这 ' + n + ' 个密钥已经是停用状态，无需改动')
    return
  }
  const scope = q.value.trim() ? '搜索「' + q.value.trim() + '」' : '全部密钥'
  modal.confirm({
    centered: true,
    title: '批量停用 ' + willChange + ' 个密钥？',
    content:
      '作用范围：' + scope + '。' +
      (already > 0 ? '其中 ' + already + ' 个本来就是停用状态，会被跳过。' : '') +
      '停用后使用这些密钥的客户端会立即收到 401，直到你重新启用它们。',
    okText: '停用这 ' + willChange + ' 个',
    cancelText: '取消',
    okType: 'danger',
    onOk: () => batch.run(filteredKeys.value, false)
  })
}
// 表格容器的 ref：行级操作（启停 / 删除）之后焦点往哪儿去的落点（见 utils/focusRow）
const tableWrap = ref<HTMLElement | null>(null)
const modalOpen = ref(false)
const saving = ref(false)
const createdKey = ref('')
const editing = ref<APIKey | null>(null)

// 表单里的一个「模型 → 渠道优先级」条目。channels 是**有序**的渠道 ID
//（数字），排前面的先被尝试 —— 它就是这个表单存在的意义。
interface ModelRouteEntry {
  model: string
  channels: number[]
}

const form = reactive({
  name: '',
  rate_limit_rpm: 0,
  // 模型集合（必填非空）：键与 model_entries 一一对应
  allowed_models: [] as string[],
  // 每模型的候选渠道（有序）。条目顺序跟随 allowed_models，
  // 由下面的 watch 同步，不单独维护
  model_entries: [] as ModelRouteEntry[],
  // 空串 = 不限制上游协议（允许跨协议转换与故障转移）；非空 = 只允许该出站协议
  upstream_protocol: ''
})

// ---- 渠道候选数据（模型与渠道选项的唯一来源）----
//
// 列表接口自带每条渠道的 models 白名单，一次请求就能同时推出
// 「可选哪些模型」与「该模型能选哪些渠道」，不需要再加接口。
const channels = ref<Channel[]>([])
const channelsLoading = ref(false)
const channelsReady = ref(false)

function routeIssue(id: number, model: string) {
  if (!channelsReady.value || channelsLoading.value) return ''
  const ch = channels.value.find((c) => c.id === id)
  if (!ch) return '已删除'
  if (!ch.enabled) return '已停用'
  return ch.models?.includes(model) ? '' : '模型不可用'
}

function refresh() {
  return Promise.all([load(), loadChannels()])
}

async function loadChannels() {
  if (channelsLoading.value) return
  channelsReady.value = false
  channelsLoading.value = true
  try {
    const res = await api.get<{ items: Channel[] }>('/channels')
    if (!Array.isArray(res.items)) throw new Error('渠道列表不完整')
    channels.value = res.items
    channelsReady.value = true
  } catch (e: any) {
    message.error('渠道候选加载失败：' + e.message)
  } finally {
    channelsLoading.value = false
  }
}

/** 渠道名查找（列表列与路由编辑器共用；渠道被删时如实显示占位） */
function channelLabelOf(id: number): string {
  const ch = channels.value.find((c) => c.id === id)
  return ch ? ch.name : '渠道 #' + id
}

/** 全部启用渠道的模型并集（去重升序）：模型下拉的选项 */
const modelOptions = computed(() => {
  const set = new Set<string>()
  for (const ch of channels.value) {
    if (!ch.enabled) continue
    for (const m of ch.models || []) set.add(m)
  }
  return Array.from(set).sort()
})

const availableModelOptions = computed(() => modelOptions.value.filter((model) => !form.allowed_models.includes(model)))

/** 指定模型的候选渠道（启用的、白名单里有它的），按名称排序稳定展示 */
function channelOptionsFor(model: string) {
  return channels.value
    .filter((ch) => ch.enabled && (ch.models || []).includes(model))
    .sort((a, b) => a.name.localeCompare(b.name))
    .map((ch) => ({ value: ch.id, label: ch.name }))
}

// allowed_models 变化时同步路由条目：新选的模型追加一个空条目，
// 取消选择的模型连条目一起删掉。条目顺序 = 选择顺序，编辑器里不单独排序。
watch(
  () => [...form.allowed_models],
  (models) => {
    const set = new Set(models)
    form.model_entries = form.model_entries.filter((e) => set.has(e.model))
    for (const m of models) {
      if (!form.model_entries.some((e) => e.model === m)) {
        form.model_entries.push({ model: m, channels: [] })
      }
    }
  }
)

// 首选表示配置里第一条有效渠道，不预测运行时的冷却和故障转移。
function firstUsable(entry: ModelRouteEntry) {
  if (!channelsReady.value) return undefined
  return entry.channels.find(id => !routeIssue(id, entry.model))
}

const routeEditor = ref<HTMLElement>()
type RouteSelection = { model: string; id: number }
const selectedRoute = ref<RouteSelection>()
const dragRoute = ref<RouteSelection>()
const dropTarget = ref<number>()

// 下拉框收起时会同步修改 aria-expanded，在捕获阶段记录按键归属。
let selectEscape: KeyboardEvent | undefined
function captureEscape(event: KeyboardEvent) {
  if ((event.target as HTMLElement).matches('[role="combobox"][aria-expanded="true"]')) {
    selectEscape = event
  }
}
function editorEscape(event: KeyboardEvent) {
  if (event === selectEscape) {
    selectEscape = undefined
    event.stopPropagation()
  } else if (selectedRoute.value) {
    event.stopPropagation()
    closeRouteActions()
  }
}

function closeRouteActions() {
  routeEditor.value?.querySelector<HTMLButtonElement>('[aria-expanded="true"].route-chip')?.focus()
  selectedRoute.value = undefined
}

function selectRoute(model: string, id: number) {
  const current = selectedRoute.value
  selectedRoute.value = current?.model === model && current.id === id ? undefined : { model, id }
}

watch(modalOpen, () => {
  selectedRoute.value = undefined
  endDrag()
})


const showRouteErrors = ref(false)
const routeGroups = computed(() => form.model_entries.map(entry => {
  const rows = entry.channels.map(id => ({
    id, name: channelLabelOf(id), issue: routeIssue(id, entry.model)
  }))
  const selection = selectedRoute.value
  const activeIndex = selection?.model === entry.model ? entry.channels.indexOf(selection.id) : -1
  const options = channelOptionsFor(entry.model).filter(o => !entry.channels.includes(o.value))
  return {
    entry, rows, options, activeIndex, active: rows[activeIndex],
    primary: firstUsable(entry),
    available: rows.filter(row => !row.issue).length
  }
}))
const canAddRoutes = computed(() => channelsReady.value && routeGroups.value.some(g => g.options.length))

function addChannel(entry: ModelRouteEntry, id: unknown) {
  const cid = Number(id)
  if (!cid || entry.channels.includes(cid)) return
  selectedRoute.value = undefined
  entry.channels.push(cid)
}
function removeChannel(entry: ModelRouteEntry, idx: number) {
  selectedRoute.value = undefined
  entry.channels.splice(idx, 1)
}

function moveChannel(entry: ModelRouteEntry, from: number, to: number) {
  const ids = entry.channels
  if (from === to || from < 0 || to < 0 || to >= ids.length) return
  ids.splice(to, 0, ids.splice(from, 1)[0])
}

function startDrag(event: DragEvent, model: string, id: number) {
  if (!event.dataTransfer) return
  selectedRoute.value = undefined
  dragRoute.value = { model, id }
  event.dataTransfer.effectAllowed = 'move'
  event.dataTransfer.setData('text/plain', String(id))
}
function dragOver(event: DragEvent, model: string, id: number) {
  if (dragRoute.value?.model !== model) return
  event.preventDefault()
  dropTarget.value = id
}
function dropRoute(entry: ModelRouteEntry, idx: number) {
  const source = dragRoute.value
  if (source?.model === entry.model) moveChannel(entry, entry.channels.indexOf(source.id), idx)
  endDrag()
}
function endDrag() {
  dragRoute.value = undefined
  dropTarget.value = undefined
}

const title = computed(() => (editing.value ? '编辑密钥' : '新建密钥'))

// ---- 表单校验（2026-09-24 UI 审评补）----
//
// 补之前：`<a-form-item label="名称" required>` 的 required 只是个**视觉星号** ——
// a-form 没绑 :model、字段没绑 name、表单没绑 :rules，失焦不校验，
// 提交失败只有顶部一句「名称必填」。这里把它接上：
// 名称失焦即校验、错误显示在输入框下方；提交前 validateForm() 兜底。
const formRef = ref<FormInstance>()

const formRules: Record<string, Rule[]> = {
  name: [
    { required: true, whitespace: true, message: '请输入密钥名称', trigger: 'blur' },
    { max: 64, message: '名字最长 64 个字符', trigger: 'blur' }
  ],
  allowed_models: [{ type: 'array', required: true, min: 1, message: '请至少选择一个模型', trigger: 'change' }],
  rate_limit_rpm: [{
    trigger: 'blur',
    validator: async () => {
      const rpm = form.rate_limit_rpm
      if (customRpm.value && (!Number.isInteger(rpm) || rpm < 1 || rpm > 1000000)) {
        throw new Error('请输入 1 到 1000000 之间的整数')
      }
    }
  }]
}

// 校验失败的统一收尾（滚动 + 聚焦）在 composables/useFormValidate.ts，
// 四个视图共用同一份
const { validateForm } = useFormValidate(formRef)

// 加载失败必须留下痕迹：只弹一个转瞬即逝的 message 的话，
// 表格紧接着显示「暂无数据」，用户会以为密钥本来就没有
const loadError = ref('')

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const res = await api.get<{ items: APIKey[] }>('/keys')
    rows.value = res.items || []
  } catch (e: any) {
    loadError.value = e.message || '加载失败'
    message.error(e.message)
  } finally {
    loading.value = false
  }
}

// 密钥明文：按需从后端解密，取到后缓存在内存里。
// 缓存是刻意的 —— 悬停和点击复制是同一个诉求的两种触发方式，
// 不缓存的话鼠标扫过列表就会打出一串解密请求。
//
// ---- 但缓存必须会过期（2026-10-11）----
//
// 原来是一份**永不过期**的映射：鼠标从列表上扫过之后，那把密钥的明文就一直在
// JS 内存里躺到这个标签页关闭为止。两个问题：
//
//   1. 机密性。共享屏幕、录屏、或者别人接手这台机器时打开 DevTools，
//      都能从内存里读到已经不再显示在屏幕上的明文。缓存本来只是为了让
//      「悬停 → 点击复制」不重复解密，这个理由撑不起「一直留着」。
//   2. 正确性。密钥在别处轮换过之后，界面还在拿旧明文……用户复制走、
//      粘进客户端、调用失败，而界面上「看起来」是好的。
//
// 所以给两个出口：60 秒 TTL（够完成「看一眼 → 复制」这个动作），
// 以及**页面一切走就全部丢掉**（那时缓存的存在理由已经不成立了）。
interface RevealResult {
  available: boolean
  key?: string
  reason?: string
}
type RevealEntry = { res: RevealResult; at: number }
const revealed = reactive<Record<number, RevealEntry | 'loading'>>({})

/** 明文缓存的存活时间：够「悬停看一眼再点复制」，又不至于一直留着 */
const REVEAL_TTL_MS = 60_000

/** 取仍然新鲜的缓存（过期即丢），没有则返回 null */
function freshReveal(id: number): RevealResult | null {
  const entry = revealed[id]
  if (!entry || entry === 'loading') return null
  if (Date.now() - entry.at > REVEAL_TTL_MS) {
    delete revealed[id]
    return null
  }
  return entry.res
}

/** 丢掉全部明文（切走页面 / 离开这一页时调用） */
function dropRevealed() {
  for (const k of Object.keys(revealed)) delete revealed[Number(k)]
}

async function ensureKey(record: APIKey): Promise<RevealResult | null> {
  const cached = freshReveal(record.id)
  if (cached) return cached
  const entry = revealed[record.id]
  if (entry === 'loading') return null
  revealed[record.id] = 'loading'
  try {
    const res = await api.get<RevealResult>('/keys/' + record.id + '/reveal')
    revealed[record.id] = { res, at: Date.now() }
    return res
  } catch (e: any) {
    const fail: RevealResult = { available: false, reason: e.message || '读取失败' }
    revealed[record.id] = { res: fail, at: Date.now() }
    return fail
  }
}

// 页面不可见即丢掉全部明文（安全上的默认动作，见上面那段说明）。
// 挂在 document 上而不是用 onDeactivated：切换浏览器标签、最小化、锁屏
// 都会触发 visibilitychange，而这些正是「人不在看着」的时刻。
function onVisibilityDrop() {
  if (document.hidden) dropRevealed()
}

function tooltipOf(record: APIKey) {
  const info = revealed[record.id]
  if (info === 'loading') return '读取中…'
  // 走 freshReveal 而不是直接读 revealed[record.id]（2026-10-11 修）：
  // 悬停提示是**唯一会把明文显示出来**的路径，它原来绕过了 TTL ——
  // 只要明文在 60 秒内被读进过缓存（鼠标扫过列表就会触发 open-change），
  // 之后每次悬停都会原样把它显示出来，而且不重新解密、永不过期。
  // 那正好推翻了上面写下的两个理由（内存里不长期留明文、别处轮换后不显示旧值）。
  // 两份取值口径必须**同一份**：只修缓存那边，显示这一边就还是漏的。
  const fresh = freshReveal(record.id)
  if (!fresh) return '悬停读取完整密钥，点击复制'
  if (!fresh.available) return fresh.reason || '明文不可用'
  return fresh.key + '（点击复制）'
}

// 写剪贴板的实现提取到了 utils/clipboard.ts（日志详情的 Trace ID 复制
// 也要用）：降级路径只维护一份，别处出问题只改一处。

// 复制成功的原位反馈（图标变形为对勾，见 useCopyFeedback 的说明）：
// 三处复制（密钥胶囊 / BaseURL 胶囊 / 新建弹窗明文）共用一个状态
const { copiedKey: copiedWhat, markCopied } = useCopyFeedback()

// 复制结果的读屏播报（2026-10-11）。
// 复制成功的视觉反馈是「图标原位变成绿色对勾」——纯视觉，读屏用户点完
// 得不到任何确认。用一行 sr-only 的 aria-live 补上（看板的实时数字播报
// 用的是同一套做法，.sr-only 见 theme.css）。
const copiedText = computed(() => {
  if (!copiedWhat.value) return ''
  if (copiedWhat.value === 'baseurl') return '已复制 BaseURL'
  if (copiedWhat.value === 'created') return '已复制新密钥'
  return '已复制密钥明文'
})

async function copyRowKey(record: APIKey) {
  const info = await ensureKey(record)
  if (!info) return
  if (!info.available || !info.key) {
    // 看不到明文不是错误，是一种正常状态（升级前创建的密钥只存过哈希）
    modal.info({ title: '看不到这把密钥的明文', content: info.reason || '明文不可用', width: 460 })
    return
  }
  if (await writeClipboard(info.key)) markCopied('key-' + record.id)
  else message.warning('复制失败，请在悬浮提示里手动选择复制')
}

// 客户端该填的调用地址 —— 中转端点和这个后台同进程、同端口（见后端 Register 里的
// /v1 与 /v1beta 路由分组），所以它就是当前访问的这个源加上 /v1。
//
// 不写死 127.0.0.1:8888：端口可能改过，也可能从别的机器用 IP 打开这个后台，
// 写死的地址复制走就是错的。带 /v1 是因为它要填进各家客户端的 Base URL 输入框，
// 客户端会把 /chat/completions 接在它后面。
const baseUrl = window.location.origin + '/v1'

async function copyBaseUrl() {
  // 与复制密钥共用 writeClipboard：http 下 clipboard API 不可用、
  // 以及 writeText 被挂起等授权这两种情况它都处理过了
  if (await writeClipboard(baseUrl)) markCopied('baseurl')
  else message.warning('复制失败，请手动选择复制')
}

// 空白表单：新建、以及放弃改动后复位时共用同一份定义
function blankForm() {
  customRpm.value = false
  showRouteErrors.value = false
  form.name = ''
  form.rate_limit_rpm = 0
  form.allowed_models = []
  form.model_entries = []
  form.upstream_protocol = ''
}

// 防误关：遮罩不再能关掉弹窗，有改动时按 X / Esc 要先确认（见 composable 顶部）
const dirty = useDirtyClose({
  open: modalOpen,
  snapshot: () => JSON.stringify(form),
  onDiscard: () => {
    editing.value = null
    createdKey.value = ''
    blankForm()
  }
})

function openCreate() {
  void loadChannels()
  editing.value = null
  blankForm()
  createdKey.value = ''
  createdRevealed.value = false
  modalOpen.value = true
  dirty.markClean()
}

function openEdit(row: APIKey) {
  void loadChannels()
  editing.value = row
  form.name = row.name
  showRouteErrors.value = false
  form.rate_limit_rpm = row.rate_limit_rpm
  form.upstream_protocol = row.upstream_protocol || ''
  customRpm.value = !RPM_PRESETS.some(p => p.value === row.rate_limit_rpm)
  form.allowed_models = [...(row.allowed_models || [])]
  // 路由条目按 allowed_models 的顺序重建（channels 是数字 ID 的有序数组）。
  // model_channels 里可能有 allowed_models 之外的孤儿键（老数据 / 直接改库），
  // 不进表单 —— 保存时会按表单的键集合整份覆盖掉
  const routes = row.model_channels || {}
  form.model_entries = (row.allowed_models || []).map((m) => ({
    model: m,
    channels: [...(routes[m] || [])]
  }))
  createdKey.value = ''
  modalOpen.value = true
  dirty.markClean()
}

// 限流额度的展示：0 表示跟随全局默认，负数表示不限
function limitText(v: number) {
  if (v === 0) return '跟随全局默认'
  if (v < 0) return '不限'
  return v + ' 次/分钟'
}

function rpmClass(v: number) {
  if (v < 0) return 'is-unlimited'
  if (v === 0) return 'is-default'
  return 'is-limit'
}

function rpmLabel(v: number) {
  if (v < 0) return '无限制'
  if (v === 0) return '全局默认'
  return `${v} RPM`
}

/** 列表「模型路由」列的一行摘要：模型 → 渠道A > 渠道B（序即优先级） */
function routeSummary(record: APIKey): { model: string; channels: number[] }[] {
  const routes = record.model_channels || {}
  return (record.allowed_models || []).map((m) => ({ model: m, channels: routes[m] || [] }))
}

function totalChannelCount(record: APIKey): number {
  const routes = record.model_channels || {}
  const allIds = new Set<number>()
  for (const cidList of Object.values(routes)) {
    for (const id of cidList) allIds.add(id)
  }
  return allIds.size
}

const routeModalOpen = ref(false)
const routeModalKey = ref<APIKey | null>(null)

function openRouteModal(record: APIKey) {
  routeModalKey.value = record
  routeModalOpen.value = true
}

const createdRevealed = ref(false)

function maskedKey(key: string): string {
  if (!key) return ''
  const prefix = key.slice(0, 7)
  return `${prefix}••••••••••••••••••••••••`
}

const NAME_PRESETS = [
  '本地 Dev 测试',
  'Claude Code 专线',
  'Cherry Studio',
  'NextChat 网页端',
  '自动化流水线 CI'
]

function filterName(input: string, option?: { value?: string | number }) {
  return String(option?.value || '').toLowerCase().includes(input.trim().toLowerCase())
}

const RPM_PRESETS = [
  { label: '跟随全局', value: 0 },
  { label: '不限', value: -1 },
  ...[60, 180, 300].map(value => ({ label: `${value} 次/分钟`, value })),
  { label: '自定义', value: 'custom' }
]
const customRpm = ref(false)

function chooseRpm(value: unknown) {
  customRpm.value = value === 'custom'
  if (!customRpm.value) form.rate_limit_rpm = Number(value)
  else if (form.rate_limit_rpm <= 0) form.rate_limit_rpm = 60
  formRef.value?.clearValidate('rate_limit_rpm')
}

function autoWireAllRoutes() {
  if (!canAddRoutes.value) return
  let addedCount = 0
  for (const { entry, options } of routeGroups.value) {
    entry.channels.push(...options.map(o => o.value))
    addedCount += options.length
  }
  message.success(`已追加 ${addedCount} 条渠道，原有顺序不变`)
}

const curlSnippet = computed(() => {
  if (!createdKey.value) return ''
  const origin = typeof window !== 'undefined' ? window.location.origin : 'http://127.0.0.1:8888'
  const model = form.allowed_models[0] || 'deepseek-r1'
  return `curl -X POST ${origin}/v1/chat/completions \\
  -H "Authorization: Bearer ${createdKey.value}" \\
  -H "Content-Type: application/json" \\
  -d '{"model":"${model}","messages":[{"role":"user","content":"Hi"}]}'`
})

async function copyCurlSnippet() {
  if (await writeClipboard(curlSnippet.value)) markCopied('curl')
  else message.warning('复制失败')
}

// 模型白名单的候选只能来自渠道（选项下发），无需去空白去重，
// cleanList 已随自由输入的 tags 模式一起退场。

// onCancel 处理「取消 / 再建一把」：已经看到明文时，这个按钮的语义是
// 「再建一把」—— 清掉明文并重置表单，弹窗留着；其余情况就是普通关闭。
//
// 普通关闭这一支走防误关（dirty.guardCancel）：改过内容就先问一句再关。
// 「再建一把」那一支**不**问 —— 用户明确点的是「再建一把」，而且此时
// 明文已经展示过、改动也已经落库，弹窗根本没打算关。
function onCancel() {
  if (saving.value) return
  if (createdKey.value) {
    createdKey.value = ''
    createdRevealed.value = false
    blankForm()
    dirty.markClean()
    return
  }
  dirty.guardCancel()
}

// closeModal 关掉弹窗并把「刚建出来的明文」清掉，下次打开是干净的表单
function closeModal() {
  modalOpen.value = false
  createdKey.value = ''
}

async function save() {
  if (saving.value) return
  // 刚创建完、弹窗还开着（在展示明文）时，确定按钮的语义是「完成」而不是
  // 「再建一把」。原来它一直绑着创建动作，用户看完明文顺手点确定，
  // 就会静默建出第二把一模一样的密钥 —— 而且可以无限点下去。
  if (createdKey.value) {
    closeModal()
    return
  }
  if (!channelsReady.value || !formRef.value) return
  showRouteErrors.value = true
  if (!(await validateForm()) || saving.value || !modalOpen.value) return
  // 把第一处问题带到视口中，长列表也能直接修正，不改动用户原有的排序。
  await nextTick()
  if (routeGroups.value.some(g => !g.rows.length || g.available !== g.rows.length)) {
    const issue = routeEditor.value?.querySelector<HTMLElement>('.route-invalid, .route-empty')
    if (issue?.matches('.route-invalid[aria-expanded="false"]')) issue.click()
    issue?.scrollIntoView({ block: 'center' })
    issue?.focus({ preventScroll: true })
    return
  }
  saving.value = true
  try {
    // 模型与路由始终整份发送：后端把两者当成一对数据校验（键要一致），
    // 单发一边反而会被拒绝
    const body = {
      name: form.name.trim(),
      rate_limit_rpm: form.rate_limit_rpm,
      upstream_protocol: form.upstream_protocol,
      allowed_models: [...form.allowed_models],
      model_channels: Object.fromEntries(
        form.model_entries.map((e) => [e.model, e.channels])
      )
    }
    if (editing.value) {
      await api.put('/keys/' + editing.value.id, body)
      message.success('已更新')
      closeModal()
      await load()
    } else {
      const res = await api.post<{ key: string }>('/keys', body)
      // 明文留在弹窗里方便立刻复制走（列表里也随时能看，见 ensureKey）
      createdKey.value = res.key
      await load()
    }
  } catch (e: any) {
    message.error(e.message)
  } finally {
    saving.value = false
  }
}

async function copyKey() {
  if (await writeClipboard(createdKey.value)) markCopied('created')
  else message.warning('复制失败，请手动选择复制')
}

// ---- 每分钟上限：真正的表单弹窗（2026-10-11 从 modal.confirm 改过来）----
//
// 原来这里是 modal.confirm + h(InputNumber)，有两个绕不过去的坑：
//
//   1. 校验不过时 onOk 无处可去。返回 resolved 会**关掉弹窗**（用户刚敲的数字
//      白填）；返回 rejected 则要读 antd 的实现才知道它「不关闭、按钮复位」，
//      而且它会把拒绝继续抛出去（_util/ActionButton.js:74）—— 控制台每次多一条
//      未处理的 Promise 拒绝。返回一个永不 settle 的 promise 更糟：按钮会
//      永远转圈（loading 只在 then/catch 里复位）。
//   2. 服务端返回的校验错误没地方放，只能弹一条顶部 message，用户看不出
//      是哪一格错了 —— 与别的表单（渠道、密钥新建）的处理方式也不一致。
//
// 换成 a-form 之后：规则写在 rules 里、错误显示在输入框正下方、提交前先
// validate()、服务端错误挂到同一个字段上（:help）。
const limitOpen = ref(false)
const limitRow = ref<APIKey | null>(null)
const limitRpm = ref(0)
const limitSaving = ref(false)
/** 服务端回来的字段级错误（本地规则查不出来的那种，如后端 400 的具体原因） */
const limitError = ref('')
const limitRef = ref<FormInstance | null>(null)

const limitRules: Rule[] = [
  {
    required: true,
    // 用 validator 而不是 type:'number'：这一格允许 -1（完全不限流），
    // 也允许 0（跟随全局默认），范围检查只能自己写
    validator: async (_r, v) => {
      if (v === null || v === undefined || v === '') throw new Error('请填一个数字')
      const n = Number(v)
      if (!Number.isFinite(n)) throw new Error('请填一个数字')
      if (n < -1) throw new Error('最小是 -1（完全不限流）')
      if (n > 1000000) throw new Error('最大是 1000000')
    }
  }
]

function setLimit(row: APIKey) {
  limitRow.value = row
  limitRpm.value = row.rate_limit_rpm
  limitError.value = ''
  limitOpen.value = true
  // 打开后焦点进输入框：这个弹窗唯一的动作就是改一个数字。
  // rAF 是等 antd 把弹窗摆好再聚焦（挂载那一拍元素还在做入场定位）
  requestAnimationFrame(() => {
    ;(limitRef.value as any)?.focus?.('rpm')
  })
}

async function submitLimit() {
  const row = limitRow.value
  if (!row) return
  limitError.value = ''
  try {
    await limitRef.value?.validate()
  } catch {
    return // 规则错误已经显示在字段下方，这里不用再做别的
  }
  limitSaving.value = true
  try {
    await api.put('/keys/' + row.id, { rate_limit_rpm: Number(limitRpm.value) })
    message.success('已更新')
    limitOpen.value = false
    await load()
    // 整表重拉销毁了触发按钮，焦点找回同一行的同一个动作。
    // 前缀必须与模板里那枚按钮的 aria-label **逐字一致** —— 它靠这个字符串
    // 定位（见 utils/focusRow）
    await nextTick()
    focusRowAction(tableWrap.value, row.id, '修改 ' + row.name + ' 的每分钟请求上限')
  } catch (e: any) {
    // 服务端说不行时把原因留在字段下方，而不是弹一条转瞬即逝的顶部提示：
    // 弹窗还开着，用户正好能就地改
    limitError.value = e?.message || '保存失败'
  } finally {
    limitSaving.value = false
  }
}

function confirmDelete(row: APIKey) {
  modal.confirm({
    centered: true,
    title: '确认删除密钥',
    content: '使用该密钥的客户端将立即无法调用。',
    okType: 'danger',
    async onOk() {
      try {
        await api.del('/keys/' + row.id)
        message.success('已删除')
        await load()
        // 行已不在列表里：焦点交给表格容器，而不是掉回 body
        await nextTick()
        focusRowAction(tableWrap.value, row.id, '删除密钥 ')
      } catch (e: any) {
        message.error(e.message)
      }
    }
  })
}

function fmt(t: string | null) {
  if (!t) return '从未使用'
  // 与全站统一口径（原来 toLocaleString 出来是斜杠分隔、月日不补零）
  return fmtTime(t)
}

onMounted(() => {
  // 两个请求互不依赖（写 rows 与写 channels 各自独立、各有各的错误处理），
  // 串行 await 会让密钥页首屏白白多等一个 RTT。ChannelsView 的 load()
  // 对三个端点就是这么并发的，这里跟上同一口径。
  void refresh()
  document.addEventListener('visibilitychange', onVisibilityDrop)
})

// 离开这一页也丢掉明文（切路由 / 关标签页）—— 这时缓存与「悬停不重复解密」
// 已经没有关系了，留着只是把机密留在内存里
onUnmounted(() => {
  document.removeEventListener('visibilitychange', onVisibilityDrop)
  dropRevealed()
})
</script>

<template>
  <div class="manage-container">
    <!-- 复制结果的读屏播报（见 script 里的说明）。.sr-only 而不是 display:none：
         后者会让它从无障碍树上消失，aria-live 也就无从播报 -->
    <p class="sr-only" aria-live="polite">{{ copiedText }}</p>
    <section class="panel manage-panel">
      <div class="manage-toolbar">
        <div class="toolbar-left">
          <a-button type="primary" @click="openCreate"><PlusOutlined /> 新建密钥</a-button>
          <a-button :loading="loading || channelsLoading" @click="refresh"><ReloadOutlined /> 刷新</a-button>
        </div>
        <!-- 客户端该填的地址放在这里：建完密钥紧接着就是把它填进客户端，
             而这一页原来只在列密钥，地址得去别处找。
             用 <button> 而不是 <span @click>（2026-10-11）：没有 tabindex 的
             span 键盘永远聚焦不到、回车也触发不了，而复制地址是这一页的
             主要动作之一。同仓 ModelWhitelistEditor 早就为同样的场景这么做了。 -->
        <a-tooltip title="点击复制这个地址">
          <button type="button" class="baseurl-pill" @click="copyBaseUrl">
            <span class="baseurl-label">BaseURL</span>
            <span class="baseurl-text">{{ baseUrl }}</span>
            <!-- 复制成功 0.9s 内图标原位变形为绿色对勾（与密钥胶囊同一套反馈） -->
            <CheckOutlined v-if="copiedWhat === 'baseurl'" class="baseurl-copy is-copied" />
            <CopyOutlined v-else class="baseurl-copy" />
          </button>
        </a-tooltip>
        <div class="toolbar-spacer" />
        <!-- 本地搜索（2026-10-11）：列表接口一次返回全量密钥，几十把之后
             「按名字找那一把」只能靠眼睛扫。搜索是纯客户端的 —— 不额外发请求，
             也不会因为搜不到而让表格进入「加载中」的错觉。
             allow-clear：搜索框有内容时必须能一键清空（否则要按七八次退格）。 -->
        <a-input
          v-model:value="q"
          class="toolbar-search"
          placeholder="搜索名称 / 密钥前缀 / 白名单"
          allow-clear
          :aria-label="'搜索密钥'"
          aria-keyshortcuts="/"
        >
          <template #prefix><SearchOutlined aria-hidden="true" /></template>
        </a-input>
        <span class="toolbar-hint">
          <!-- 搜索时改说「找到 N 个 / 共 M 个」：只显示「共 3 个」会让用户
               以为密钥被删了 -->
          <template v-if="q.trim()">找到 {{ total }} 个 / 共 {{ rows.length }} 个</template>
          <template v-else>共 {{ rows.length }} 个密钥</template>
        </span>
      </div>

      <DataState
        :error="loadError"
        :has-data="rows.length > 0"
        :loading="loading"
        title="密钥列表加载失败"
        @retry="load"
      >
      <!-- scroll.x 必须不小于各列宽度之和（名称 150 + 密钥 170 + 模型路由 340
           + 最后使用 150 + 限流 130 + 状态 90 + 操作 132 = 1162）：
           声明偏小时右侧固定的「操作」列会盖住左边最后一列，
           表现为表头被截断、单元格内容被压住，而且不报错。
           （原「模型白名单 160 + 分组白名单 180」合并成「模型路由 340」，
           总宽不变。）操作 200 -> 132 是图标按钮那一次，见操作列上方的注释。 -->
      <!-- 表格外层只为一件事存在：给「删掉一行之后焦点往哪儿去」一个落点。
           tabindex="-1" 让它可被程序化聚焦但不进 Tab 序 —— 没有它的话，
           焦点会掉回 body，键盘用户要从页面顶部重新 Tab 一遍（见 utils/focusRow）。 -->
      <div ref="tableWrap" tabindex="-1">
      <a-table :data-source="pagedRows" :loading="loading" :pagination="pagination" row-key="id" size="small" :scroll="{ x: 1162 }">
        <template #emptyText>
          <!-- 空态自带行动按钮：原来只有一句「点『新建密钥』创建第一个」，
               让用户自己去工具栏找那颗按钮（2026-10-10）。
               2026-10-11 补搜索分支：搜索无结果 ≠ 一把密钥都没有，
               后者给「新建」是对的，前者给「新建」是把用户往错方向引 -->
          <EmptyState v-if="q.trim()" size="sm" text="没有匹配的密钥">
            <template #action>
              <a-button size="small" @click="q = ''">清空搜索</a-button>
            </template>
          </EmptyState>
          <EmptyState v-else size="sm" text="还没有密钥">
            <template #action>
              <a-button type="primary" @click="openCreate"><PlusOutlined /> 新建密钥</a-button>
            </template>
          </EmptyState>
        </template>
        <a-table-column title="名称" data-index="name" :width="150">
          <template #default="{ record }">
            <div>{{ record.name }}</div>
            <div v-if="record.upstream_protocol" class="upstream-pin-tag"
              :title="'限定上游协议：' + protocolLabel(record.upstream_protocol) + '（首跳、重试与冷却接管均不跨协议降级）'">
              仅 {{ upstreamPinShortLabel(record.upstream_protocol) }}
            </div>
          </template>
        </a-table-column>
        <a-table-column title="密钥" :width="170">
          <template #default="{ record }">
            <!-- 胶囊 + 悬停看全量 + 点击复制：三个动作都指向同一件事
                 「我要把这把密钥拿去用」。明文按需从后端解密，不随列表下发。

                 destroy-tooltip-on-hide（2026-10-11）：antd 默认把提示的 DOM
                 留在页面上（只是隐藏），于是「悬停看过一次」的全量明文会一直
                 躺在 DOM 里 —— 打开 DevTools 就能读到，而屏幕上什么都没有。
                 关掉即销毁之后，明文只在它真的显示时存在于 DOM 中。 -->
            <a-tooltip
              placement="topLeft"
              :title="tooltipOf(record)"
              :destroy-tooltip-on-hide="true"
              @open-change="(open: boolean) => open && ensureKey(record)"
            >
              <button type="button" class="key-pill" @click="copyRowKey(record)">
                <KeyOutlined />
                <span class="key-text">{{ record.key_prefix }}…</span>
                <!-- 复制成功 0.9s 内图标原位变形为绿色对勾：复制发生在
                     这颗胶囊上，反馈也留在这里，不再打断视线去顶部弹消息 -->
                <CheckOutlined v-if="copiedWhat === 'key-' + record.id" class="key-copy is-copied" />
                <CopyOutlined v-else class="key-copy" />
              </button>
            </a-tooltip>
          </template>
        </a-table-column>
        <a-table-column title="模型路由" :width="340">
          <template #default="{ record }">
            <span v-if="!routeSummary(record).length" class="muted">未配置模型</span>
            <!-- 简略信息：悬浮出拓扑浮层，点击打开详情弹窗 -->
            <a-popover
              v-else
              placement="topLeft"
              trigger="hover"
              overlay-class-name="route-detail-popover"
            >
              <button
                type="button"
                class="route-brief-pill"
                title="悬停预览路由流向，点击查看完整拓扑"
                @click="openRouteModal(record)"
              >
                <div class="brief-tags">
                  <ModelTag :name="routeSummary(record)[0].model" />
                  <span v-if="routeSummary(record).length > 1" class="brief-more">
                    +{{ routeSummary(record).length - 1 }}
                  </span>
                </div>
                <span class="brief-summary-count">
                  {{ routeSummary(record).length }} 模型 · {{ totalChannelCount(record) }} 渠道
                </span>
              </button>
              <template #content>
                <div class="route-popover-content">
                  <div class="route-pop-head">
                    <span class="route-pop-title">{{ record.name }} 的模型路由</span>
                    <span class="route-pop-badge">{{ routeSummary(record).length }} 个模型</span>
                  </div>
                  <div class="route-pop-list">
                    <div v-for="entry in routeSummary(record)" :key="entry.model" class="route-line">
                      <ModelTag :name="entry.model" />
                      <span class="route-arrow">➔</span>
                      <span v-if="!entry.channels.length" class="route-missing">未配置渠道</span>
                      <div v-else class="route-pipeline">
                        <template v-for="(cid, i) in entry.channels" :key="cid">
                          <span v-if="i > 0" class="pipe-arrow">›</span>
                          <span
                            class="route-channel-node"
                            :class="{ 'is-missing': !!routeIssue(cid, entry.model), 'is-primary-route': firstUsable(entry) === cid }"
                            :title="(firstUsable(entry) === cid ? '首选：' : '优先级 #' + (i + 1) + '：') + channelLabelOf(cid)"
                          >
                            <span class="node-grip" aria-hidden="true">⋮</span>
                            <span class="node-idx">{{ i === 0 ? '1' : i + 1 }}</span>
                            {{ channelLabelOf(cid) }}<small v-if="routeIssue(cid, entry.model)" class="route-missing"> · {{ routeIssue(cid, entry.model) }}</small>
                          </span>
                        </template>
                      </div>
                    </div>
                  </div>
                  <div class="route-pop-foot">
                    <button type="button" class="route-pop-edit-btn" @click="openRouteModal(record)">
                      查看弹窗详情
                    </button>
                    <button type="button" class="route-pop-edit-btn is-primary" @click="openEdit(record)">
                      <EditOutlined /> 编辑路由
                    </button>
                  </div>
                </div>
              </template>
            </a-popover>
          </template>
        </a-table-column>
        <a-table-column title="最后使用" :width="150">
          <template #default="{ record }">{{ fmt(record.last_used_at) }}</template>
        </a-table-column>
        <a-table-column title="限流" :width="130">
          <template #default="{ record }">
            <button
              type="button"
              class="rpm-tachometer-pill"
              :class="rpmClass(record.rate_limit_rpm)"
              :title="'点击调整限流（当前：' + limitText(record.rate_limit_rpm) + '）'"
              @click="setLimit(record)"
            >
              <span v-if="record.rate_limit_rpm < 0" class="rpm-symbol">∞</span>
              <span v-else-if="record.rate_limit_rpm === 0" class="rpm-symbol">⚙</span>
              <span v-else class="rpm-symbol">⚡</span>
              <span class="rpm-val">{{ rpmLabel(record.rate_limit_rpm) }}</span>
            </button>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="90">
          <template #default="{ record }">
            <a-tag :color="record.enabled ? 'green' : 'default'">{{ record.enabled ? '启用' : '停用' }}</a-tag>
          </template>
        </a-table-column>
        <!-- 操作列：只保留编辑与删除（用户要求精简） -->
        <a-table-column title="操作" :width="80" fixed="right">
          <template #default="{ record }">
            <a-space :size="4">
              <a-tooltip title="编辑密钥：名称、限额、路由与状态">
                <a-button
                  class="table-icon-btn"
                  type="text"
                  size="small"
                  :aria-label="'编辑密钥 ' + record.name"
                  @click="openEdit(record)"
                >
                  <EditOutlined />
                </a-button>
              </a-tooltip>
              <a-tooltip title="删除密钥">
                <a-button
                  class="table-icon-btn is-danger"
                  type="text"
                  size="small"
                  :aria-label="'删除密钥 ' + record.name"
                  @click="confirmDelete(record)"
                >
                  <DeleteOutlined />
                </a-button>
              </a-tooltip>
            </a-space>
          </template>
        </a-table-column>
      </a-table>
      </div>
      </DataState>
    </section>

    <a-modal
      :open="modalOpen"
      :class="{ 'api-key-editor': !createdKey }"
      :confirm-loading="saving"
      :ok-button-props="{ disabled: !createdKey && !channelsReady }"
      :width="modalWidth(720)"
      :ok-text="createdKey ? '完成' : editing ? '保存更改' : '创建密钥'"
      :cancel-text="createdKey ? '再建一把' : '取消'"
      centered
      destroy-on-close
      :mask-closable="false"
      @ok="save"
      @cancel="onCancel"
    >
      <template #title>
        <div class="editor-title">
          {{ createdKey ? '密钥创建成功' : title }}
          <code v-if="editing && !createdKey" class="mono" title="密钥前缀，只读">{{ editing.key_prefix }}…</code>
        </div>
      </template>
      <a-form v-if="!createdKey" ref="formRef" :model="form" :rules="formRules" layout="vertical" class="key-form"
        @keydown.esc.capture="captureEscape" @keydown.esc="editorEscape">
        <div class="key-fields">
          <a-form-item label="密钥名称" name="name">
            <AutoComplete v-model:value="form.name" placeholder="输入名称或选择常用名称"
              :options="NAME_PRESETS.map(value => ({ value }))" :filter-option="filterName" />
          </a-form-item>
          <a-form-item label="每分钟请求上限" name="rate_limit_rpm">
            <div class="rpm-controls">
              <a-select :value="customRpm ? 'custom' : form.rate_limit_rpm" :options="RPM_PRESETS"
                aria-label="限流模式" @change="chooseRpm" />
              <a-form-item-rest v-if="customRpm">
                <a-input-number v-model:value="form.rate_limit_rpm" :min="1" :max="1000000"
                  :precision="0" :controls="false" aria-label="自定义每分钟请求上限" addon-after="RPM" />
              </a-form-item-rest>
            </div>
          </a-form-item>
        </div>
        <a-form-item label="可调用模型" name="allowed_models" class="allowed-models">
          <a-select v-model:value="form.allowed_models" mode="multiple" show-search :loading="channelsLoading"
            :disabled="!channelsReady" placeholder="搜索并选择模型，可多选" aria-label="可调用模型"
                        :options="availableModelOptions.map(value => ({ value, label: value }))"
            :not-found-content="availableModelOptions.length ? '没有匹配的模型' : modelOptions.length ? '所有可用模型已添加' : '请先在渠道管理中启用模型和上游密钥'" />
        </a-form-item>
        <a-form-item label="限定上游协议" name="upstream_protocol" class="upstream-pin-item">
          <template #label>
            限定上游协议
            <a-tooltip title="按上游凭据的实际出站协议过滤（凭据留空协议时取渠道默认协议）。开启后不会在请求失败或凭据冷却时切换到其它协议的密钥。">
              <InfoCircleOutlined />
            </a-tooltip>
          </template>
          <a-select v-model:value="form.upstream_protocol" :options="API_KEY_UPSTREAM_PROTOCOLS" aria-label="限定上游协议" />
          <div class="upstream-pin-hint" :class="{ 'is-pinned': !!form.upstream_protocol }">
            {{ form.upstream_protocol
              ? upstreamPinHint(form.upstream_protocol)
              : '默认不限制：上游可跨协议转换与故障转移。若希望 /v1/responses 只走 OpenAI Responses 上游并原生直通、绝不退化成 Chat Completions，请选择「OpenAI Responses」。' }}
          </div>
        </a-form-item>
        <div v-if="channelsLoading" class="channel-load" role="status"><a-spin size="small" />正在加载渠道…</div>
        <div v-else-if="!channelsReady" class="channel-load" role="alert">
          渠道加载失败，暂时无法保存
          <a-button size="small" @click="loadChannels"><ReloadOutlined />重新加载</a-button>
        </div>
        <section v-else-if="routeGroups.length" ref="routeEditor" class="route-editor" aria-label="渠道优先级">
          <header class="route-header-bar">
            <h3>渠道优先级</h3>
            <span class="order-note">从左到右依次尝试，拖动排序或点击编辑</span>
            <a-tooltip title="为所有已选模型追加可用渠道，保留原有顺序">
              <a-button size="small" :disabled="!canAddRoutes" @click="autoWireAllRoutes">补齐所有渠道</a-button>
            </a-tooltip>
          </header>
          <section v-for="{ entry, rows: candidates, options, primary, available, active, activeIndex } in routeGroups"
            :key="entry.model" class="route-entry" :aria-label="entry.model">
            <div class="route-head">
              <ModelTag :name="entry.model" />
              <span class="route-count" :class="{ 'route-problem': available < candidates.length }">
                {{ available }}/{{ candidates.length }} 可用
              </span>
            </div>
            <div class="route-chain">
              <ol v-if="candidates.length" class="route-list" :aria-label="entry.model + ' 的渠道优先级'">
                <li v-for="({ id, name, issue }, idx) in candidates" :key="id" class="route-item">
                  <button type="button" class="route-chip" draggable="true"
                    :class="{ 'route-invalid': issue, 'route-primary': id === primary,
                      'drop-target': dragRoute?.model === entry.model && dropTarget === id && dragRoute.id !== id }"
                    :aria-expanded="active?.id === id" :title="name + (issue ? ' · ' + issue + '，请移除' : ' · 点击编辑，拖动排序')"
                    @click="selectRoute(entry.model, id)" @dragstart="startDrag($event, entry.model, id)"
                    @dragover="dragOver($event, entry.model, id)" @drop.prevent="dropRoute(entry, idx)" @dragend="endDrag"
                    @keydown.alt.left.prevent="moveChannel(entry, idx, idx - 1)"
                    @keydown.alt.right.prevent="moveChannel(entry, idx, idx + 1)">
                    <span class="route-idx">{{ idx + 1 }}</span>
                    <span class="route-name">{{ name }}</span>
                    <span v-if="issue" class="route-status">{{ issue }}</span>
                    <span v-else-if="id === primary" class="route-status">首选</span>
                  </button>
                </li>
              </ol>
              <a-select v-if="options.length" class="add-candidate" size="small" :value="null" show-search
                option-filter-prop="label" placeholder="添加渠道" :aria-label="'为 ' + entry.model + ' 添加渠道'"
                :dropdown-match-select-width="200" :options="options" @change="(v: unknown) => addChannel(entry, v)" />
              <span v-if="!candidates.length" class="route-empty" :class="{ 'route-problem': showRouteErrors || !options.length }" tabindex="-1">
                {{ options.length ? '请至少添加一条渠道' : '暂无渠道，请移除此模型或检查渠道配置' }}
              </span>
              <div v-if="active" class="route-actions" role="group" :aria-label="'编辑 ' + active.name">
                <span class="action-name" :title="active.name">{{ active.name }}</span>
                <a-button type="text" size="small" :disabled="activeIndex === 0 || !!active.issue"
                  @click="moveChannel(entry, activeIndex, 0)"><VerticalAlignTopOutlined />置顶</a-button>
                <a-button type="text" size="small" :disabled="activeIndex === 0"
                  @click="moveChannel(entry, activeIndex, activeIndex - 1)"><ArrowLeftOutlined />前移</a-button>
                <a-button type="text" size="small" :disabled="activeIndex === candidates.length - 1"
                  @click="moveChannel(entry, activeIndex, activeIndex + 1)"><ArrowRightOutlined />后移</a-button>
                <a-button type="text" size="small" danger @click="removeChannel(entry, activeIndex)">移除</a-button>
                <a-button type="text" size="small" aria-label="收起操作" @click="closeRouteActions"><CloseOutlined /></a-button>
              </div>
            </div>
          </section>
        </section>
      </a-form>

      <!-- 创建成功后：收敛隐藏表单，展示纯粹聚焦的凭据交付舱（方案 3 & 4） -->
      <div v-else class="created-key-deliverable">
        <a-alert
          type="success"
          show-icon
          message="密钥创建成功"
          description="该密钥已安全落库。此明文仅在此刻展示一次，请立即复制并妥善保管。"
        />
        <!-- 绝密密码机防窥揭示舱（方案 6） -->
        <div class="cryptex-reveal-chamber">
          <div class="cryptex-header">
            <span class="cryptex-badge">ONE-TIME SECRET VAULT</span>
            <span class="cryptex-note">一次性凭据 · 阅后即焚</span>
          </div>
          <div class="cryptex-body">
            <code class="cryptex-code mono">
              {{ createdRevealed ? createdKey : maskedKey(createdKey) }}
            </code>
            <div class="cryptex-actions">
              <a-button
                type="text"
                size="small"
                class="cryptex-eye-btn"
                :title="createdRevealed ? '点击防窥遮蔽' : '点击揭示明文'"
                @click="createdRevealed = !createdRevealed"
              >
                <EyeInvisibleOutlined v-if="createdRevealed" />
                <EyeOutlined v-else />
              </a-button>
              <a-button type="primary" size="small" class="cryptex-copy-btn" @click="copyKey">
                <CheckOutlined v-if="copiedWhat === 'created'" class="btn-copy-ok" />
                <CopyOutlined v-else />
                {{ copiedWhat === 'created' ? '已复制' : '复制密钥' }}
              </a-button>
            </div>
          </div>
        </div>

        <!-- 即开即用 cURL 接入测试台（方案 4） -->
        <div class="curl-test-deck">
          <div class="curl-deck-head">
            <span class="curl-deck-title">⚡ 极速接入测试（终端一键运行）</span>
            <button type="button" class="curl-copy-btn" @click="copyCurlSnippet">
              <CheckOutlined v-if="copiedWhat === 'curl'" class="btn-copy-ok" />
              <CopyOutlined v-else />
              {{ copiedWhat === 'curl' ? '已复制命令' : '复制 cURL' }}
            </button>
          </div>
          <pre class="curl-snippet mono"><code>{{ curlSnippet }}</code></pre>
        </div>
      </div>
    </a-modal>

    <!-- 每分钟上限（2026-10-11 从 modal.confirm 改过来，理由见 setLimit 上方）：
         规则错误显示在输入框正下方、服务端错误挂在同一个字段上，
         校验不过时弹窗**不关**，用户原地改一个数就能重试 -->
    <a-modal
      v-model:open="limitOpen"
      :title="'设置每分钟请求上限 · ' + (limitRow?.name || '')"
      :width="modalWidth(400)"
      :confirm-loading="limitSaving"
      :mask-closable="false"
      ok-text="保存"
      @ok="submitLimit"
    >
      <a-form ref="limitRef" layout="vertical" style="margin-top: 12px">
        <a-form-item
          label="每分钟请求上限"
          name="rpm"
          :rules="limitRules"
          :validate-status="limitError ? 'error' : undefined"
          :help="limitError || undefined"
        >
          <a-input-number v-model:value="limitRpm" :min="-1" :max="1000000" style="width: 100%" />
        </a-form-item>
      </a-form>
      <div class="field-hint">
        填 0 表示跟随全局默认；填 -1 表示这把密钥完全不限流（适合本地压测）。
      </div>
    </a-modal>

    <!-- 模型路由详情独立弹窗（点击时弹窗显示详细的模型和路由详情） -->
    <a-modal
      v-model:open="routeModalOpen"
      :title="(routeModalKey?.name || '') + ' 的模型路由拓扑'"
      :width="modalWidth(640)"
      :footer="null"
      centered
    >
      <div v-if="routeModalKey" class="route-modal-detail">
        <div class="route-modal-desc">
          共配置 <strong>{{ routeSummary(routeModalKey).length }}</strong> 个模型，
          涉及 <strong>{{ totalChannelCount(routeModalKey) }}</strong> 条渠道候选。调用时将严格按每个模型的渠道顺序进行故障转移。
        </div>
        <div class="route-modal-list">
          <div v-for="entry in routeSummary(routeModalKey)" :key="entry.model" class="route-line">
            <ModelTag :name="entry.model" />
            <span class="route-arrow">➔</span>
            <span v-if="!entry.channels.length" class="route-missing">未配置渠道</span>
            <div v-else class="route-pipeline">
              <template v-for="(cid, i) in entry.channels" :key="cid">
                <span v-if="i > 0" class="pipe-arrow">›</span>
                <span
                  class="route-channel-node"
                  :class="{ 'is-missing': !!routeIssue(cid, entry.model), 'is-primary-route': firstUsable(entry) === cid }"
                  :title="(firstUsable(entry) === cid ? '首选：' : '优先级 #' + (i + 1) + '：') + channelLabelOf(cid)"
                >
                  <span class="node-grip" aria-hidden="true">⋮</span>
                  <span class="node-idx">{{ i === 0 ? '1' : i + 1 }}</span>
                  {{ channelLabelOf(cid) }}<small v-if="routeIssue(cid, entry.model)" class="route-missing"> · {{ routeIssue(cid, entry.model) }}</small>
                </span>
              </template>
            </div>
          </div>
        </div>
        <div class="route-modal-footer">
          <a-button type="primary" @click="routeModalOpen = false; openEdit(routeModalKey)">
            <EditOutlined /> 前往编辑此密钥路由
          </a-button>
          <a-button @click="routeModalOpen = false">关闭</a-button>
        </div>
      </div>
    </a-modal>

    <!-- 批量管理战术悬浮舱（方案 7） -->
    <Transition name="dock-slide">
      <div v-if="filteredKeys.length >= 2" class="tactical-dock" role="region" aria-label="批量管理战术舱">
        <div class="dock-content">
          <span class="dock-badge">已锁定 {{ filteredKeys.length }} 密钥</span>
          <div class="dock-actions">
            <a-button
              type="primary"
              size="small"
              :loading="batch.running.value"
              @click="batch.run(filteredKeys, true)"
            >
              <PlayCircleOutlined /> 批量启用
            </a-button>
            <a-button
              size="small"
              danger
              :loading="batch.running.value"
              @click="confirmBatchDisable"
            >
              <StopOutlined /> 批量停用
            </a-button>
          </div>
          <span v-if="batch.running.value" class="dock-progress">
            正在处理 {{ batch.progress.value.done }}/{{ batch.progress.value.total }}
          </span>
        </div>
      </div>
    </Transition>
  </div>
</template>

<style scoped>
.manage-container { padding: var(--gap); }
.manage-panel { padding: 0; overflow: hidden; }
.manage-toolbar { display: flex; align-items: center; gap: var(--gap); padding: var(--gap); min-height: 64px; }
.field-hint { margin-top: 4px; font-size: var(--font-size-sm); color: var(--color-text-secondary); }
.upstream-pin-tag {
  display: inline-block;
  margin-top: 2px;
  padding: 0 6px;
  border-radius: 4px;
  font-size: var(--font-size-xs);
  color: var(--text-blue);
  background: color-mix(in oklab, var(--color-primary) 8%, transparent);
  border: 1px solid var(--color-border);
}
.upstream-pin-hint {
  margin-top: 6px;
  font-size: var(--font-size-xs);
  line-height: 1.6;
  color: var(--text-gray);
}
.upstream-pin-hint.is-pinned { color: var(--text-amber); }
.toolbar-left { display: flex; gap: var(--gap); }
.toolbar-spacer { flex: 1; }
/* 批量处理进度：见渠道页同名前缀的说明（它是一个过程状态，不该抢注意力） */
.batch-progress { color: var(--color-text-secondary); font-size: var(--font-size-sm); }
.toolbar-hint { color: var(--color-text-secondary); font-size: var(--font-size-md); }
/* BaseURL 胶囊：与密钥胶囊同一套视觉语言，但走中性色 —— 它只是陈列一条
   可以复制走的地址，用主色会和旁边的「新建密钥」抢注意力。
   它是 <button>（键盘可达，见模板注释），所以浏览器默认的边框/底色/字体
   要显式写回来 —— 下面这几行就是原来 <span> 时的取值，观感一字未变。 */
.baseurl-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  max-width: 340px;
  padding: 3px 10px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-control);
  background: var(--color-bg);
  color: inherit;
  font-family: inherit;
  font-size: var(--font-size-sm);
  line-height: 20px;
  text-align: left;
  cursor: var(--cursor-hand);
  transition: border-color 0.2s ease;
}
.baseurl-pill:hover { border-color: var(--color-primary); }
.baseurl-label { flex: none; color: var(--color-text-secondary); }
/* 地址是代码类内容，等宽便于逐段核对；太长时省略号收尾，不撑破工具栏 */
.baseurl-text {
  font-family: var(--font-family-mono);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.baseurl-copy { flex: none; opacity: 0.55; transition: opacity 0.2s ease; }
.baseurl-pill:hover .baseurl-copy { opacity: 1; color: var(--text-primary-ink); }
/* ---- 复制成功的原位变形（三处复制共用这套观感）----
   图标换成绿色对勾并做一次小弹出；颜色用 --text-green（正文级语义色，
   白底 5.13:1 / 暗色卡片 6.22:1），成功也是要被读到的一档信息。
   opacity/color 带 !important 是刻意的：胶囊上的对勾平时 opacity:0
   （悬停才显示）、悬停时还会染成主色，而复制刚发生时用户已点完、
   指针多半已移开，反馈必须此刻可见、且必须是成功色 —— 普通权重压不过
   那两条悬停规则。keyframes（copy-pop）在 theme.css 全局层，与日志详情共用 */
.is-copied {
  color: var(--text-green) !important;
  opacity: 1 !important;
  animation: copy-pop 0.22s cubic-bezier(0.2, 0, 0, 1);
}
.btn-copy-ok { color: var(--text-green); animation: copy-pop 0.22s cubic-bezier(0.2, 0, 0, 1); }
.muted { color: var(--color-text-secondary); }
/* 密钥胶囊：与渠道胶囊同一套视觉语言（浅底 + 圆角 + 同色文字），
   但用等宽字体 —— 密钥是代码类内容，逐字符比对时等宽好读得多。
   它是 <button>（键盘可达，见模板注释）：边框/字体/文字色显式写回，
   取值就是原来 <span> 时的那些，观感一字未变。 */
.key-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  max-width: 100%;
  padding: 1px 8px;
  border: none;
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-primary) 13%, transparent);
  /* 13% 主色底上主色文字只有 2.89:1；ink 版 5.17:1。
     底色仍留在主色系里，观感不变。 */
  color: var(--text-primary-ink);
  font-family: var(--font-family-mono);
  font-size: var(--font-size-sm);
  line-height: 18px;
  text-align: left;
  cursor: var(--cursor-hand);
  transition: background 0.2s ease;
}
.key-pill:hover { background: color-mix(in oklab, var(--color-primary) 22%, transparent); }
.key-text { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.key-copy { opacity: 0; transition: opacity 0.2s ease; }
.key-pill:hover .key-copy { opacity: 0.75; }

/* 触屏上没有 hover，而复制图标平时是 opacity:0 —— 手机上用户根本看不出
   这颗胶囊可以点（2026-10-11）。粗指针设备下让它常显，代价是胶囊略挤，
   收益是「这里能复制」这件事第一次变得可见。 */
@media (pointer: coarse) {
  .key-copy { opacity: 0.75; }
}

/* ---- 模型路由：列表摘要列（方案 3：流道管道与拓扑） ---- */
/* ---- 简略路由胶囊（微型概览） ---- */
.route-brief-pill {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  max-width: 100%;
  box-sizing: border-box;
  padding: 2px 8px;
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-bg) 60%, var(--color-fg));
  border: 1px solid var(--color-border);
  cursor: var(--cursor-hand);
  transition: all 0.2s var(--ease-expo);
  text-align: left;
  overflow: hidden;
}

.route-brief-pill:hover {
  border-color: color-mix(in oklab, var(--color-primary) 50%, var(--color-border));
  background: var(--color-icon-hover-bg);
  transform: translateY(-1px);
}

.brief-tags {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  min-width: 0;
  flex: 0 1 auto;
  overflow: hidden;
}

.brief-tags :deep(.model-tag) {
  max-width: 130px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.brief-more {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  padding: 0 4px;
  height: 18px;
  border-radius: var(--radius-pill);
  background: color-mix(in oklab, var(--color-text-secondary) 15%, transparent);
  color: var(--color-text-secondary);
  font-size: var(--font-size-2xs);
  font-family: var(--font-family-mono);
}

.brief-summary-count {
  font-size: var(--font-size-xs);
  color: var(--color-text-secondary);
  white-space: nowrap;
  flex: none;
}

/* ---- 路由详情悬浮浮层（Popover） ---- */
.route-popover-content {
  width: min(440px, 85vw);
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 2px;
}

.route-pop-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding-bottom: 6px;
  border-bottom: 1px solid var(--color-border);
}

.route-pop-title {
  font-size: var(--font-size-sm);
  font-weight: 600;
  color: var(--color-text);
}

.route-pop-badge {
  font-size: var(--font-size-xs);
  font-family: var(--font-family-mono);
  color: var(--text-primary-ink);
  background: color-mix(in oklab, var(--color-primary) 12%, transparent);
  padding: 1px 6px;
  border-radius: var(--radius-pill);
}

.route-pop-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-height: 280px;
  overflow-y: auto;
  padding-right: 4px;
}

.route-pop-foot {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
  padding-top: 8px;
  border-top: 1px solid var(--color-border);
}

.route-pop-edit-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 3px 10px;
  border-radius: var(--radius-control);
  font-size: var(--font-size-xs);
  border: 1px solid var(--color-border);
  background: transparent;
  color: var(--color-text-secondary);
  cursor: var(--cursor-hand);
  transition: all 0.15s ease;
}

.route-pop-edit-btn:hover {
  color: var(--color-text);
  border-color: var(--color-text-secondary);
}

.route-pop-edit-btn.is-primary {
  background: color-mix(in oklab, var(--color-primary) 15%, transparent);
  border-color: color-mix(in oklab, var(--color-primary) 35%, transparent);
  color: var(--text-primary-ink);
}

.route-pop-edit-btn.is-primary:hover {
  background: color-mix(in oklab, var(--color-primary) 25%, transparent);
}

/* ---- 独立路由详情 Modal 弹窗 ---- */
.route-modal-detail {
  display: flex;
  flex-direction: column;
  gap: 14px;
  margin-top: 8px;
}

.route-modal-desc {
  font-size: var(--font-size-sm);
  line-height: 1.6;
  color: var(--color-text-secondary);
  padding: 8px 12px;
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-bg) 60%, var(--color-fg));
  border: 1px solid var(--color-border);
}

.route-modal-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
  max-height: 380px;
  overflow-y: auto;
  padding: 4px 6px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-panel);
}

.route-modal-footer {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
  margin-top: 4px;
}

.route-summary { display: flex; flex-direction: column; gap: 4px; }
.route-line { display: flex; align-items: center; flex-wrap: wrap; gap: 4px; min-width: 0; }
.route-arrow { color: var(--text-primary-ink); font-size: var(--font-size-xs); opacity: 0.8; }
.route-pipeline { display: inline-flex; align-items: center; flex-wrap: wrap; gap: 4px; }
.pipe-arrow { color: var(--color-text-secondary); font-size: var(--font-size-xs); opacity: 0.6; }
.route-channel-node {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 1px 6px 1px 4px;
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-border) 35%, transparent);
  border: 1px solid var(--color-border);
  font-size: var(--font-size-xs);
  color: var(--color-text);
  transition: all 0.2s var(--ease-expo);
}
.route-channel-node:hover {
  border-color: var(--color-primary);
  background: color-mix(in oklab, var(--color-primary) 10%, transparent);
  transform: translateY(-1px);
}
.route-channel-node .node-idx {
  font-size: var(--font-size-2xs);
  font-family: var(--font-family-mono);
  background: color-mix(in oklab, var(--color-text) 12%, transparent);
  border-radius: 2px;
  padding: 0 3px;
  color: var(--color-text-secondary);
}
.node-grip {
  color: var(--color-text-secondary);
  opacity: 0.5;
  font-size: var(--font-size-2xs);
  margin-right: -2px;
}
.route-channel-node.is-missing, .route-missing {
  color: var(--text-red);
  font-size: var(--font-size-xs);
  border-color: color-mix(in oklab, var(--color-red) 30%, var(--color-border));
}

.route-channel-node.is-primary-route {
  border-color: color-mix(in oklab, var(--color-orange) 45%, var(--color-border));
  background: color-mix(in oklab, var(--color-orange) 10%, var(--color-bg));
}
.route-channel-node.is-primary-route .node-idx {
  background: color-mix(in oklab, var(--color-orange) 25%, transparent);
  color: var(--text-amber);
  font-weight: 700;
}

/* 调用密钥编辑器：仅正文滚动，所有模型的候选渠道保持展开。 */
:global(.api-key-editor .ant-modal-content) { padding: 0; }
:global(.api-key-editor .ant-modal-header) { background: transparent; margin: 0; padding: 16px 20px; }
:global(.api-key-editor .ant-modal-body) { padding: 0 20px 16px; max-height: calc(100dvh - 152px); }
:global(.api-key-editor .ant-modal-footer) { margin: 0; border-top: 1px solid var(--color-border); padding: 12px 20px; }
.editor-title { display: flex; align-items: center; gap: 12px; padding-right: 32px; }
.editor-title code, .order-note, .route-count, .route-idx, .route-empty, .switch-note, .key-help {
  font-size: var(--font-size-sm);
  font-weight: 400;
  color: var(--color-text-secondary);
}
.editor-title code { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.key-form { display: grid; grid-template-columns: minmax(0, 1fr); gap: 12px; }
.key-fields { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px 16px; }
.key-form :deep(.ant-form-item) { margin-bottom: 0; min-width: 0; }
.key-form :deep(.ant-form-item-label) { padding-bottom: 4px; }
.key-form :deep(.ant-form-item-label > label) { height: 20px; font-size: var(--font-size-md); }
.rpm-controls, .switch-field, .channel-load { display: flex; align-items: center; gap: 8px; }
.rpm-controls > * { flex: 1; min-width: 0; }
.rpm-controls :deep(.ant-input-number-group-wrapper) { flex: 1.4; }
.rpm-controls :deep(.ant-input-number) { width: 100%; }
.switch-field { min-height: 28px; font-size: var(--font-size-md); flex-wrap: wrap; }
.key-help { cursor: help; }
.allowed-models :deep(.ant-select-selection-item) { max-width: 100%; }
.route-header-bar, .route-head, .route-chain, .route-actions, .route-chip, .route-list {
  display: flex;
  align-items: center;
  gap: 8px;
}
.route-header-bar { min-height: 32px; margin-bottom: 8px; flex-wrap: wrap; }
.route-header-bar h3 { font-size: var(--font-size-panel); font-weight: 600; color: var(--color-text); margin: 0; }
.route-header-bar :deep(.ant-btn) { margin-left: auto; height: 28px; }
.route-entry {
  display: grid;
  grid-template-columns: 164px minmax(0, 1fr);
  gap: 12px;
  align-items: start;
  padding: 8px 0;
  border-top: 1px solid var(--color-border);
}
.route-head { flex-direction: column; align-items: flex-start; gap: 2px; min-width: 0; }
.route-head :deep(.model-tag) { min-width: 0; }
.route-count { padding-left: 8px; font-variant-numeric: tabular-nums; line-height: 16px; }
.route-chain, .route-list { flex-wrap: wrap; gap: 6px; min-width: 0; }
.route-chain { min-height: 42px; }
.route-list { margin: 0; padding: 0; list-style: none; max-width: 100%; }
.route-item { display: flex; align-items: center; gap: 6px; max-width: 100%; min-width: 0; }
.route-item + .route-item::before { content: '›'; color: var(--color-text-secondary); }
.route-chip {
  min-width: 0;
  height: 32px;
  gap: 6px;
  padding: 0 8px;
  font-size: var(--font-size-md);
  color: var(--color-text);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-control);
  background: var(--color-fg);
  cursor: grab;
}
.route-chip:active { cursor: grabbing; }
.route-idx { font-variant-numeric: tabular-nums; }
.route-name { overflow: hidden; text-overflow: ellipsis; max-width: 152px; white-space: nowrap; }
.route-status { flex: none; font-size: var(--font-size-sm); }
.route-primary { background: color-mix(in srgb, var(--color-primary) 8%, var(--color-fg)); }
.route-primary .route-status { color: var(--text-primary-ink); }
.route-invalid .route-status, .route-problem { color: var(--text-red); }
.route-chip:hover, .route-chip[aria-expanded='true'] { border-color: var(--text-primary-ink); }
.add-candidate { width: 104px; }
.add-candidate :deep(.ant-select-selector) { min-height: 32px; align-items: center; }
.add-candidate :deep(.ant-select-selection-placeholder) { color: var(--color-text-secondary); }
.route-actions {
  flex: 1 0 100%;
  min-width: 0;
  gap: 4px;
  flex-wrap: wrap;
  padding: 4px;
  background: var(--color-bg);
  border-radius: var(--radius-control);
}
.route-actions :deep(.ant-btn) { padding-inline: 4px; height: 28px; font-size: var(--font-size-sm); }
.action-name { flex: 1; min-width: 0; overflow-wrap: anywhere; padding-left: 4px; font-size: var(--font-size-sm); }
.route-chip.drop-target, .route-chip:focus-visible, .route-invalid:focus, .route-empty:focus, .key-help:focus-visible {
  outline: 2px solid var(--text-primary-ink);
  outline-offset: -2px;
  border-radius: var(--radius-control);
}
@media (max-width: 640px) {
  :global(.api-key-editor .ant-modal-body) { padding-inline: 12px; }
  :global(.api-key-editor .ant-modal-header) { padding-inline: 12px; }
  :global(.api-key-editor .ant-modal-footer) { padding-inline: 12px; }
  .key-fields { grid-template-columns: minmax(0, 1fr); }
  .order-note { order: 1; width: 100%; }
  .route-entry { grid-template-columns: minmax(0, 1fr); gap: 8px; }
  .route-head { flex-direction: row; align-items: center; gap: 8px; }
  .route-count { margin-left: auto; flex: none; }
  .route-chain { min-height: 0; }
  .action-name { flex-basis: 100%; }
  .route-actions { gap: 0; justify-content: space-between; }
  .route-actions :deep(.ant-btn) { height: 32px; padding-inline: 2px; }
}

/* ---- 即开即用 cURL 接入测试台（方案 4） ---- */
.created-key-deliverable {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.curl-test-deck {
  border-radius: var(--radius-panel);
  border: 1px solid var(--color-border);
  background: color-mix(in oklab, var(--color-bg) 75%, var(--color-fg));
  overflow: hidden;
}
.curl-deck-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 6px 12px;
  background: color-mix(in oklab, var(--color-bg) 50%, var(--color-fg));
  border-bottom: 1px solid var(--color-border);
}
.curl-deck-title {
  font-size: var(--font-size-xs);
  font-weight: 600;
  color: var(--color-text);
}
.curl-copy-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 8px;
  border-radius: var(--radius-control);
  font-size: var(--font-size-xs);
  border: 1px solid var(--color-border);
  background: transparent;
  color: var(--color-text-secondary);
  cursor: var(--cursor-hand);
  transition: all 0.15s ease;
}
.curl-copy-btn:hover {
  border-color: var(--color-primary);
  color: var(--text-primary-ink);
}
.curl-snippet {
  margin: 0;
  padding: 10px 12px;
  font-size: var(--font-size-xs);
  line-height: 1.6;
  color: var(--text-primary-ink);
  overflow-x: auto;
  white-space: pre-wrap;
  word-break: break-all;
}

.key-box {
  display: flex;
  align-items: center;
  gap: var(--gap);
  margin-top: 8px;
  padding: 8px;
  border: 1px dashed var(--color-border);
  border-radius: var(--radius-control);
  word-break: break-all;
}
.key-box code { flex: 1; font-family: var(--font-family-mono); font-size: var(--font-size-sm); }

/* ---- 战术悬浮舱（方案 7） ---- */
.tactical-dock {
  position: fixed;
  bottom: 24px;
  left: 50%;
  transform: translateX(-50%);
  z-index: 990;
  pointer-events: none;
}

.dock-content {
  pointer-events: auto;
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 6px 14px;
  background: color-mix(in oklab, var(--color-fg) 85%, transparent);
  backdrop-filter: blur(12px);
  -webkit-backdrop-filter: blur(12px);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-pill);
  box-shadow: 0 8px 28px rgba(0, 0, 0, 0.28), inset 0 1px 0 rgba(255, 255, 255, 0.15);
}

.dock-badge {
  font-size: var(--font-size-xs);
  font-family: var(--font-family-mono);
  color: var(--color-text-secondary);
}

.dock-actions {
  display: flex;
  align-items: center;
  gap: 6px;
}

.dock-progress {
  font-size: var(--font-size-xs);
  color: var(--text-primary-ink);
}

.dock-slide-enter-active,
.dock-slide-leave-active {
  transition: all 0.3s var(--ease-expo);
}

.dock-slide-enter-from,
.dock-slide-leave-to {
  transform: translate(-50%, 28px);
  opacity: 0;
}

/* ---- 限流转速仪表盘微胶囊（方案 2） ---- */
.rpm-tachometer-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 1px 8px;
  border-radius: var(--radius-control);
  font-family: var(--font-family-mono);
  font-size: var(--font-size-xs);
  line-height: 20px;
  border: 1px solid var(--color-border);
  background: color-mix(in oklab, var(--color-bg) 60%, var(--color-fg));
  color: var(--color-text);
  cursor: var(--cursor-hand);
  transition: all 0.2s var(--ease-expo);
}

.rpm-tachometer-pill:hover {
  transform: translateY(-1px);
  border-color: color-mix(in oklab, var(--color-primary) 50%, var(--color-border));
}

.rpm-tachometer-pill.is-unlimited {
  background: color-mix(in oklab, var(--color-blue) 12%, transparent);
  color: var(--text-blue);
  border-color: color-mix(in oklab, var(--color-blue) 30%, transparent);
}

.rpm-tachometer-pill.is-limit {
  background: color-mix(in oklab, var(--color-green) 12%, transparent);
  color: var(--text-green);
  border-color: color-mix(in oklab, var(--color-green) 30%, transparent);
}

.rpm-tachometer-pill.is-default {
  color: var(--color-text-secondary);
}

.rpm-symbol {
  font-size: var(--font-size-2xs);
}

/* ---- 绝密密码机防窥揭示舱（方案 6） ---- */
.cryptex-reveal-chamber {
  margin-top: 12px;
  border-radius: var(--radius-panel);
  border: 1px solid color-mix(in oklab, var(--color-primary) 35%, var(--color-border));
  background: color-mix(in oklab, var(--color-primary) 5%, var(--color-bg));
  overflow: hidden;
}

.cryptex-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 6px 12px;
  background: color-mix(in oklab, var(--color-primary) 10%, transparent);
  border-bottom: 1px solid color-mix(in oklab, var(--color-primary) 20%, transparent);
}

.cryptex-badge {
  font-family: var(--font-family-mono);
  font-size: var(--font-size-2xs);
  letter-spacing: 0.08em;
  font-weight: 700;
  color: var(--text-primary-ink);
}

.cryptex-note {
  font-size: var(--font-size-2xs);
  color: var(--color-text-secondary);
}

.cryptex-body {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 10px 12px;
}

.cryptex-code {
  flex: 1;
  font-size: var(--font-size-sm);
  color: var(--text-primary-ink);
  word-break: break-all;
  user-select: all;
}

.cryptex-actions {
  display: flex;
  align-items: center;
  gap: 6px;
  flex: none;
}
</style>

