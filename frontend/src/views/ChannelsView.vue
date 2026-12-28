<script setup lang="ts">
import { computed, h, nextTick, onMounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { message, modal } from '@/utils/feedback'
import {
  PlusOutlined,
  ReloadOutlined,
  DeleteOutlined,
  EditOutlined,
  ThunderboltOutlined,
  CloudDownloadOutlined,
  WarningOutlined,
  InfoCircleOutlined,
  SearchOutlined,
  // 批量启停那两枚（2026-10-11）：图标是逐文件引入的，没有全局注册 ——
  // 漏了 import 的表现是「控制台一条 Failed to resolve component 警告 +
  // 按钮上只剩文字」，而 vue-tsc 与几个守卫脚本都抓不到它
  PlayCircleOutlined,
  StopOutlined,
  CopyOutlined
} from '@ant-design/icons-vue'
// FormInstance 用于「提交前先校验、失败时聚焦并滚动到第一个出错字段」
import type { FormInstance, Rule } from 'ant-design-vue/es/form'
import { api } from '@/api/client'
import { onLive } from '@/composables/useLive'
import { useFormValidate } from '@/composables/useFormValidate'
import { useDirtyClose } from '@/composables/useDirtyClose'
import { usePopoverA11y } from '@/composables/usePopoverA11y'
import { modalWidth } from '@/utils/modalWidth'
import DataState from '@/components/DataState.vue'
import EmptyState from '@/components/EmptyState.vue'
import ChannelKeysEditor from '@/components/ChannelKeysEditor.vue'
import {
  type ChannelKeyDraft,
  defaultKeyDraft,
  keysPayload,
  normaliseKeyDrafts,
  sameUpstreamConfig,
  testableModels,
  validateKeysForSave
} from '@/components/channelKeys'
import ModelWhitelistEditor, { type WhitelistRow } from '@/components/ModelWhitelistEditor.vue'
// Proxy 只用于代理下拉的选项类型
import type { Proxy } from '@/api/types'
import ChannelIcon from '@/components/ChannelIcon.vue'
import ChannelLifeDot from '@/components/ChannelLifeDot.vue'
import { PROTOCOLS, type Channel, type ChannelBinding } from '@/api/types'
import { fmtTime, pad2 } from '@/utils/fmtTime'
import { emptyRate, pickRate } from '@/components/ChannelRateEditor.vue'
// 本地搜索 + 客户端分页（四张管理表共用，判据在 components/tableTools.ts 有单测）
import { useTableTools } from '@/composables/useTableTools'
// 批量启停（与密钥页共用：顺序执行、失败不中断、汇报失败名单）
import { useBatchToggle } from '@/composables/useBatchToggle'
// 行级操作（删除 / 启停）之后把焦点还给同一行的同一个按钮：整表重拉会销毁
// 触发按钮，焦点否则掉回 body（见 utils/focusRow 的说明）
import { focusRowAction } from '@/utils/focusRow'

// 渠道不再携带币种：新账目统一按内置 USD 目录计价。
type ChannelRow = Channel & {
  models?: string[]
  model_count?: number
  /** 未定价白名单条数（由服务端按内置目录匹配计算） */
  unpriced_count?: number
  keys?: ChannelKeyDraft[]
  key_count?: number
}

const loading = ref(false)
const rows = ref<ChannelRow[]>([])

// 显示顺序按 id 升序（建渠道顺序）—— 分组与 weight 已随 2026-10-26 的
// 重构移除：转发顺序不再由渠道决定，而由每把密钥的「模型 → 渠道优先级」
// 配置决定（见密钥页），所以这里只剩一个稳定的展示序。
const visibleRows = computed(() => [...rows.value].sort((a, b) => a.id - b.id))

// 本地搜索 + 客户端分页（2026-10-11）：接口一次返回全量渠道，几十上百个之后
// 「按名字找那条渠道」只能靠眼睛扫。
//
// searchText 覆盖这一页能看到的全部文本：名称、模型（白名单里的模型名 ——
// 「哪个渠道能用 glm」是最常问的）、代理名。代理名是查出来的，
// 所以这里调那个现成的查表函数，不留第二份状态。
const {
  q,
  rows: pagedRows,
  pagination,
  total: matchCount,
  filtered: filteredRows
} = useTableTools(visibleRows, {
  storageKey: 'channels-page-size',
  searchText: (r) =>
    [r.name, (r.models || []).join(' '), proxyName(r.proxy_id)].filter(Boolean).join(' ')
})

const route = useRoute()
watch(
  () => route.query.q,
  (queryQ) => {
    q.value = queryQ ? String(queryQ) : ''
  },
  { immediate: true }
)

// 批量启停（2026-10-11）：作用在**当前筛选结果**上，而不是勾选框 ——
// 理由（尤其是宽度那一条）见 composables/useBatchToggle.ts 的文件头。
//
// `filtered` 而不是 `pagedRows`：作用范围是「当前筛选下的全部」，不是「这一页」。
// 分页只是显示的切分，用户说「停掉这批」指的是搜出来的这一批。
const batch = useBatchToggle<ChannelRow>({
  noun: '渠道',
  label: (r) => r.name,
  setEnabled: async (r, enabled) => {
    // 单条接口原样复用：批量不是一条新的写路径，只是把同一件事做很多次
    await api.put('/channels/' + r.id, { enabled })
  },
  reload: load
})

/** 当前筛选结果的文字描述：批量确认框里要重复一遍，避免「以为在改一批、其实在改全部」 */
const batchScopeText = computed(() => {
  const parts: string[] = []
  if (q.value.trim()) parts.push('搜索「' + q.value.trim() + '」')
  return parts.length ? parts.join(' + ') : '无搜索条件'
})

/** 停用是不可逆的高影响动作（正在用的客户端会立刻失败），所以先确认一次 */
function confirmBatchDisable() {
  const n = filteredRows.value.length
  if (!n) return
  // 确认框里报的是**真正会改动的条数**，不是筛选结果的总数：
  // 结果里混着已停用的行是常态，报错了用户会以为提示在骗他（见 useBatchToggle.needChange）
  const willChange = batch.needChange(filteredRows.value, false).length
  const already = n - willChange
  if (willChange === 0) {
    message.info('这 ' + n + ' 个渠道已经是停用状态，无需改动')
    return
  }
  modal.confirm({
    centered: true,
    title: '批量停用 ' + willChange + ' 个渠道？',
    content:
      '作用范围：' + batchScopeText.value + '。' +
      (already > 0 ? '其中 ' + already + ' 个本来就是停用状态，会被跳过。' : '') +
      '停用后这些渠道立即不再承接请求，使用它们的密钥会改用候选列表里的下一条渠道。',
    okText: '停用这 ' + willChange + ' 个',
    cancelText: '取消',
    okType: 'danger',
    onOk: () => batch.run(filteredRows.value, false)
  })
}

const modalOpen = ref(false)
const editing = ref<ChannelRow | null>(null)
const saving = ref(false)

// 渠道图标选择器：图标按钮贴在渠道名称输入框左侧，弹出紧凑面板编辑图标。
// 关闭主弹窗时同步合上，避免 teleport 到 body 的弹层留在页面上。
const iconPanelOpen = ref(false)
const iconBtn = ref<HTMLElement | null>(null)
const iconPanel = ref<HTMLElement | null>(null)
usePopoverA11y({
  open: iconPanelOpen,
  trigger: iconBtn,
  panel: iconPanel
})
watch(modalOpen, (open) => {
  if (!open) iconPanelOpen.value = false
})

// 渠道、模型与凭据整份提交，必须全部读完才能编辑。
const editLoading = ref(false)
const editError = ref('')

const form = reactive({
  name: '',
  protocol: 'openai-chat',
  base_url: '',
  keys: [defaultKeyDraft()] as ChannelKeyDraft[],
  // 出站代理：0 = 直连，所有模型共用
  proxy_id: 0,
  // 渠道图标：data URI / 图片地址 / 一两个字符，空表示用默认图标
  icon: '',
  // 单渠道并发上限。新建时给 10：不限并发会让一条渠道把上游打满，
  // 而用户多半没意识到「不限」就是当前的行为
  max_concurrency: 10,
  // 白名单随渠道一起提交：新建渠道时就把「能跑哪些模型」填完
  models: [] as WhitelistRow[]
})

// 渠道出站代理列表
const proxies = ref<Proxy[]>([])

const showKeyErrors = ref(false)
const title = computed(() => (editing.value ? '编辑渠道' : '新建渠道'))
// 表单的地址/协议/代理是否与已保存渠道一致：只有未改时探测才能走 GET ?key_id= 保存凭据
const savedConfigUnchanged = computed(() =>
  !!editing.value &&
  sameUpstreamConfig(
    { base_url: form.base_url, protocol: form.protocol, proxy_id: form.proxy_id },
    { base_url: editing.value.base_url, protocol: editing.value.protocol, proxy_id: editing.value.proxy_id }
  )
)

// ---- 表单校验（2026-09-24 UI 审评补）----
//
// 补之前的状态：a-form-item 上的 required 只是个**视觉星号** ——
// a-form 没绑 :model、字段没绑 name、表单没绑 :rules，全前端
// `:rules / formRef / validate()` 零命中。填错只得到顶部一句 message，
// 七百像素宽的弹窗里用户得自己找是哪个字段漏了；输入框失焦也没有任何反应。
//
// 现在的分工：
//   · 格式类约束（必填、URL 形态）交给 rules —— 失焦即校验，错误就显示在字段下方；
//   · 需要跨字段判断的（白名单非空、兜底模型必须在白名单里）留在 save() 里，
//     它们不是「这个框填错了」，给字段挂红框反而指错了地方；
//   · 值域固定、不可能为空的（上游协议）只在模板上留 required 星号，
//     不进 rules —— 详见模板里那两处的注释。
const formRef = ref<FormInstance>()

// 上游地址的形态：允许 http/https，也允许只写域名（后端会补协议，见 relay 的按协议补全）。
// 这里不追求严格的 URL 语法 —— 拦的是「明显写错」的那种，
// 真正的判据是后端能不能连通（渠道页有「测试连通性」按钮）。
function looksLikeUrl(v: string): boolean {
  const s = v.trim()
  if (!s) return false
  if (/\s/.test(s)) return false // 带空格的几乎一定是粘贴时带了尾巴
  return /^(https?:\/\/)?[\w.-]+(:\d+)?(\/\S*)?$/i.test(s)
}

const rules: Record<string, Rule[]> = {
  name: [
    { required: true, message: '给这条渠道起个名字：列表、日志与看板都用它标识上游', trigger: 'blur' },
    { max: 64, message: '名字最长 64 个字符', trigger: 'blur' }
  ],
  base_url: [
    { required: true, message: '上游地址必填：转发时请求会发到这里', trigger: 'blur' },
    {
      validator: (_rule: Rule, value: string) =>
        !value || looksLikeUrl(value)
          ? Promise.resolve()
          : Promise.reject('地址格式不对：写 https://api.example.com/v1 或只写域名都行，但不能带空格'),
      trigger: 'blur'
    }
  ]
}

// 校验失败的统一收尾（滚动 + 聚焦到第一个出错的字段）在
// composables/useFormValidate.ts 里，四个视图共用同一份 ——
// 「点保存后视野与焦点该落在哪里」是同一件事，不该在四页各写一遍。
const { validateForm } = useFormValidate(formRef)

// 加载失败必须留下痕迹：只弹一个转瞬即逝的 message 的话，
// 表格紧接着显示「暂无数据」，用户会以为本来就没有渠道
const loadError = ref('')

/** 代理名；直连（0）或代理已被删掉时返回空，列表里就不显示这一行 */
function proxyName(id: number) {
  if (!id) return ''
  return proxies.value.find((p) => p.id === id)?.name || '已删除的代理 #' + id
}

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const [c, px] = await Promise.all([
      api.get<{ items: ChannelRow[] }>('/channels'),
      api.get<{ items: Proxy[] }>('/proxies')
    ])
    rows.value = c.items || []
    proxies.value = px.items || []
  } catch (e: any) {
    loadError.value = e.message || '加载失败'
    message.error(e.message)
  } finally {
    loading.value = false
  }
}

function openCreate() {
  showKeyErrors.value = false
  // 作废路上还没回来的回填请求：新建表单此刻是一张空表，被上一个渠道的
  // 数据填上就变成「顶着新渠道的名字、用着旧渠道的白名单」去建渠道
  openSeq++
  editing.value = null
  editLoading.value = false
  editError.value = ''
  blankForm()
  modalOpen.value = true
  dirty.markClean()
}

// 空白表单：新建、以及放弃改动后复位时共用同一份定义。
// 注意它**不**碰 openSeq —— 作废在途回填是调用方的事（见两处 openSeq++）
function blankForm() {
  Object.assign(form, {
    name: '',
    protocol: 'openai-chat',
    base_url: '',
    keys: [defaultKeyDraft()] as ChannelKeyDraft[],
    proxy_id: 0,
    icon: '',
    max_concurrency: 10,
    models: [
      { public_name: '', upstream_name: '', enabled: true, ...emptyRate() }
    ]
  })
}

// 防误关：遮罩不再能关掉弹窗，有改动时按 X / Esc 要先确认（见 composable 顶部）。
// 这个表单有十来段字段，误触遮罩的代价最大，所以它是本次防误关的重点对象。
const dirty = useDirtyClose({
  open: modalOpen,
  snapshot: () => JSON.stringify(form),
  onDiscard: () => {
    // 顺手作废在途的回填：弹窗已经关了，晚到的响应不该再往这张表上写
    // （否则下次打开前的这段时间里，表单里躺着一份「看不见但存在」的数据）
    openSeq++
    editing.value = null
    blankForm()
    editLoading.value = false
    editError.value = ''
  }
})

// bindingRows 把接口返回的白名单行转成表单行。
// 倍率与时段规则必须一起带上：编辑一次渠道再保存，提交的就是这张表，
// 漏掉它们等于把用户配好的倍率全部清零。思考档位来自内置目录，不随表单提交。
//
// 2026-10-27：单价已迁到模型级，这里不再搬价格字段 —— 搬了反而是错的
// （白名单行上已经没有那些列）。
function bindingRows(items: ChannelBinding[]): WhitelistRow[] {
  return items.map((b) => ({
    public_name: b.public_name,
    upstream_name: b.upstream_name === b.public_name ? '' : b.upstream_name,
    enabled: b.enabled,
    ...pickRate(b)
  }))
}

interface UpstreamPreset {
  name: string
  label: string
  protocol: string
  base_url: string
  icon: string
  models: { public_name: string; upstream_name: string }[]
}

const UPSTREAM_PRESETS: UpstreamPreset[] = [
  {
    name: 'DeepSeek 官方',
    label: 'DeepSeek 官方',
    protocol: 'openai-chat',
    base_url: 'https://api.deepseek.com/v1',
    icon: 'https://api.deepseek.com/favicon.ico',
    models: [
      { public_name: 'deepseek-chat', upstream_name: 'deepseek-chat' },
      { public_name: 'deepseek-reasoner', upstream_name: 'deepseek-reasoner' }
    ]
  },
  {
    name: 'SiliconFlow 硅基流动',
    label: '硅基流动',
    protocol: 'openai-chat',
    base_url: 'https://api.siliconflow.cn/v1',
    icon: 'https://siliconflow.cn/favicon.ico',
    models: [
      { public_name: 'deepseek-ai/DeepSeek-V3', upstream_name: 'deepseek-ai/DeepSeek-V3' },
      { public_name: 'deepseek-ai/DeepSeek-R1', upstream_name: 'deepseek-ai/DeepSeek-R1' },
      { public_name: 'Qwen/Qwen2.5-72B-Instruct', upstream_name: 'Qwen/Qwen2.5-72B-Instruct' }
    ]
  },
  {
    name: 'Google Gemini',
    label: 'Google Gemini',
    protocol: 'gemini-generateContent',
    base_url: 'https://generativelanguage.googleapis.com',
    icon: 'https://www.gstatic.com/lamda/images/favicon_v1_150160cddff7f294ce30.svg',
    models: [
      { public_name: 'gemini-2.5-pro', upstream_name: 'gemini-2.5-pro' },
      { public_name: 'gemini-2.5-flash', upstream_name: 'gemini-2.5-flash' }
    ]
  },
  {
    name: 'OpenRouter',
    label: 'OpenRouter',
    protocol: 'openai-chat',
    base_url: 'https://openrouter.ai/api/v1',
    icon: 'https://openrouter.ai/favicon.ico',
    models: [
      { public_name: 'deepseek/deepseek-r1', upstream_name: 'deepseek/deepseek-r1' },
      { public_name: 'anthropic/claude-3.7-sonnet', upstream_name: 'anthropic/claude-3.7-sonnet' }
    ]
  },
  {
    name: 'OpenAI 官方',
    label: 'OpenAI 官方',
    protocol: 'openai-chat',
    base_url: 'https://api.openai.com/v1',
    icon: 'https://openai.com/favicon.ico',
    models: [
      { public_name: 'gpt-4o', upstream_name: 'gpt-4o' },
      { public_name: 'gpt-4o-mini', upstream_name: 'gpt-4o-mini' },
      { public_name: 'o3-mini', upstream_name: 'o3-mini' }
    ]
  },
  {
    name: 'Anthropic 官方',
    label: 'Anthropic 官方',
    protocol: 'anthropic-messages',
    base_url: 'https://api.anthropic.com',
    icon: 'https://anthropic.com/favicon.ico',
    models: [
      { public_name: 'claude-3-7-sonnet-20250219', upstream_name: 'claude-3-7-sonnet-20250219' },
      { public_name: 'claude-3-5-haiku-20241022', upstream_name: 'claude-3-5-haiku-20241022' }
    ]
  }
]

function applyUpstreamPreset(p: UpstreamPreset) {
  if (!form.name || form.name === '新渠道' || UPSTREAM_PRESETS.some(item => item.name === form.name)) {
    form.name = p.name
  }
  form.protocol = p.protocol
  form.base_url = p.base_url
  if (p.icon) form.icon = p.icon
  if (p.models && p.models.length > 0) {
    form.models = p.models.map((m) => ({
      public_name: m.public_name,
      upstream_name: m.upstream_name,
      enabled: true,
      ...emptyRate()
    }))
  }
  message.success(`已应用「${p.name}」模板配置`)
}

function onBaseUrlBlur() {
  let u = form.base_url.trim()
  if (!u) return
  if (!/^https?:\/\//i.test(u)) {
    u = 'https://' + u
  }
  u = u.replace(/\/+$/, '')
  form.base_url = u
}

// openSeq 是「表单被打开的次数」计数器：异步回填只认最后一次，更早的一律作废。
//
// 竞态形状（第三轮审查 F-中1）：点渠道 A 打开弹窗，趁请求没回来又点渠道 B。
// A 的响应晚到，把 editing 与 form.models 覆盖成 A 的配置，而弹窗上显示的是
// B 的名字 —— 用户对着 B 编辑，保存下去的内容是「B 的名称 + A 的白名单与
// 兜底设置」，等于用 A 的模型配置整表替换掉 B 的。列表长、网络慢、或者只是
// 手快连点两下都会触发，而且保存成功、看不出异常。
//
// 判据用自增序号而不是 `editing.value?.id !== row.id`：后者挡不住
// 「A → B → 再点回 A」——A 的两次请求乱序返回时，先发的那次也能通过 id 比对。
let openSeq = 0

async function openEdit(row: ChannelRow) {
  showKeyErrors.value = false
  const seq = ++openSeq
  // 先打开弹窗展示加载态，三份最新数据都到齐后才显示可编辑的表单。
  //
  // 为什么要校正：extra_config 是**整块覆盖**提交的，而 row 是 rows.value 里的
  // 快照 —— 它可能是几分钟前 load() 拿到的。用过期快照回填，保存时就会把
  // 期间由别处写进去的键（自定义请求头等）静默删掉。
  editing.value = row
  blankForm()
  editError.value = ''
  editLoading.value = true
  modalOpen.value = true
  dirty.markClean()
  try {
    const [listRes, modelsRes, keysRes] = await Promise.all([
      api.get<{ items: ChannelRow[] }>('/channels'),
      api.get<{ items: ChannelBinding[] }>('/channels/' + row.id + '/models'),
      api.get<{ items: ChannelKeyDraft[] }>('/channels/' + row.id + '/keys')
    ])
    // 等这一趟的工夫里用户可能已经切到别的渠道（或点了新建）：这次的结果
    // 已经过期，写回去就是把 A 的配置盖在 B 的表单上（见 openSeq 的注释）
    if (seq !== openSeq) return
    const fresh = (listRes.items || []).find((c) => c.id === row.id)
    if (!fresh) throw new Error('渠道已不存在，请刷新列表')
    if (!Array.isArray(modelsRes.items) || !Array.isArray(keysRes.items)) {
      throw new Error('模型或密钥列表不完整')
    }
    editing.value = fresh
    form.name = fresh.name
    form.protocol = fresh.protocol
    form.base_url = fresh.base_url
    form.proxy_id = fresh.proxy_id || 0
    form.icon = fresh.icon || ''
    form.max_concurrency = Number(fresh.extra_config?.max_concurrency) || 0
    form.models = bindingRows(modelsRes.items)
    form.keys = normaliseKeyDrafts(keysRes.items)
    dirty.markClean()
  } catch (e: any) {
    if (seq !== openSeq) return
    editError.value = '读取渠道配置失败：' + e.message
  } finally {
    if (seq === openSeq) editLoading.value = false
  }
}

// 白名单在提交前先自查一遍：后端也会校验，但等一个来回再报错体验差得多
function whitelistPayload(): WhitelistRow[] | null {
  const rows = form.models
    .map((r) => ({
      public_name: r.public_name.trim(),
      upstream_name: r.upstream_name.trim(),
      enabled: r.enabled,
      ...pickRate(r)
    }))
    .filter((r) => r.public_name || r.upstream_name)
  const seen = new Set<string>()
  for (const r of rows) {
    if (!r.public_name) {
      message.warning('有白名单条目只填了上游模型名，请补上对外模型名')
      return null
    }
    if (seen.has(r.public_name)) {
      message.warning('模型白名单里对外名重复：' + r.public_name)
      return null
    }
    seen.add(r.public_name)
  }
  return rows
}

// buildExtraConfig 在原有扩展配置上只改并发上限。
//
// 单独提交一个 { max_concurrency } 会把 headers 等键整体覆盖掉 ——
// 「改个并发把自定义请求头弄没了」是那种当场看不出、过几天才发作的问题。
//
// **base 必须传「刚拉下来的最新值」，不能沿用编辑弹窗打开时的快照。**
// extra_config 只保留当前表单维护的并发字段；旧 default_model 键由后端兼容层剥离。
function buildExtraConfig(base: Record<string, unknown> | null | undefined): Record<string, unknown> {
  const extra: Record<string, unknown> = { ...(base || {}) }
  if (form.max_concurrency > 0) {
    extra.max_concurrency = form.max_concurrency
  } else {
    delete extra.max_concurrency
  }
  return extra
}

// 模型必须命中渠道白名单才会路由。

async function save() {
  if (saving.value || editLoading.value || editError.value) return
  const seq = openSeq
  if (!(await validateForm()) || seq !== openSeq || saving.value) return
  showKeyErrors.value = true
  const models = whitelistPayload()
  if (!models) return
  if (!models.length) {
    message.warning('请至少填一个模型：没有白名单的渠道不会参与任何路由')
    return
  }
  const keyError = validateKeysForSave(form.keys, models.map((m) => m.public_name))
  if (keyError) {
    await nextTick()
    document.querySelector('.channel-edit-modal .key-error')?.scrollIntoView({ block: 'center' })
    message.warning(keyError)
    return
  }
  saving.value = true
  try {
  // extra_config 的基底用 editing.value 上的那一份 —— 它在 openEdit 时
  // 已经被**最新的**渠道数据校正过（见那里的注释），不是过期快照。
    // 保存前不再重复拉一次：那次拉取与本函数是同一个事件循环里的两个动作，
    // 中间没有用户操作窗口，多打一次请求换不来更新的数据
    const payload: Record<string, unknown> = {
      name: form.name.trim(),
      protocol: form.protocol,
      base_url: form.base_url.trim(),
      proxy_id: form.proxy_id || 0,
      // 总是带上：空字符串的语义是「清空图标，回到默认」，
      // 不传的话用户就没法把自定义图标去掉
      icon: form.icon.trim(),
      // extra_config 里有别的键（自定义请求头等），必须整个带着走，
      // 否则改一次并发就把它们抹掉了
      extra_config: buildExtraConfig((editing.value?.extra_config as any) || {}),
      models,
      keys: keysPayload(form.keys)
    }
    if (editing.value) {
      await api.put('/channels/' + editing.value.id, payload)
      message.success('更新成功')
    } else {
      await api.post('/channels', payload)
      message.success('创建成功')
    }
    if (seq === openSeq) {
      modalOpen.value = false
      blankForm()
      dirty.markClean()
    }
    await load()
  } catch (e: any) {
    message.error(e.message)
  } finally {
    saving.value = false
  }
}

// 复制渠道。
//
// 确认后由**后端**整份复制，而不是前端把表单重提交一遍：渠道密钥在库里
// 只有密文，列表接口从不下发明文，前端能拿到的只有 api_key_hint
// （sk-****abcd）。前端复制会把这些假密钥写进新渠道 —— 看起来正常，
// 转发时全部 401，得等真正用起来才发现。
//
// 副本默认停用：它带着同一个上游密钥与同一份白名单，自动启用就会与源渠道
// 抢流量。用户复制一般是为了改点东西（换密钥、换地址）再启用。
const duplicatingId = ref(0)

function confirmDuplicate(row: Channel) {
  modal.confirm({
    centered: true,
    title: '复制渠道',
    content:
      '将复制一份「' + row.name + '」，包含密钥、模型白名单、倍率与时段规则。' +
      '副本默认停用，改好再启用。',
    okText: '复制',
    cancelText: '取消',
    async onOk() {
      duplicatingId.value = row.id
      try {
        const created = await api.post<Channel>('/channels/' + row.id + '/duplicate', {})
        message.success('已复制为「' + created.name + '」')
        await load()
        // 焦点落到新行的编辑按钮上：刚复制完通常就要改它
        await nextTick()
        focusRowAction(tableWrap.value, created.id, '编辑渠道 ')
      } catch (e: any) {
        message.error(e.message)
      } finally {
        duplicatingId.value = 0
      }
    }
  })
}

function confirmDelete(row: Channel) {
  modal.confirm({
    centered: true,
    title: '确认删除渠道',
    content: '将同时解除该渠道下的所有模型绑定，此操作不可撤销。',
    okType: 'danger',
    async onOk() {
      try {
        await api.del('/channels/' + row.id)
        message.success('已删除')
        await load()
        // 行已经不在列表里了，焦点交给表格容器（tabindex="-1"）——
        // 不然它会掉回 body，键盘用户要从页面顶部重新 Tab 一遍（见 utils/focusRow）
        await nextTick()
        focusRowAction(tableWrap.value, row.id, '删除渠道 ')
      } catch (e: any) {
        message.error(e.message)
      }
    }
  })
}

// 从上游抓图标。
//
// 走预览接口而不是 /channels/:id/icon：新建渠道时还没有 ID，而「填了上游
// 地址就该能看图标」是用户的自然预期。抓取结果只填进表单，保存仍由用户点
// 「保存」完成 —— 抓图标是挑图，不该顺带写库。
const iconFetching = ref(false)

async function fetchIcon() {
  if (!form.base_url.trim()) {
    message.warning('先填上游地址，再获取图标')
    return
  }
  iconFetching.value = true
  try {
    // 用当前表单里的地址去抓（而不是库里那份）：用户刚改完地址就点获取，
    // 期望的是从新地址抓。proxy_id 一起带上，让抓取走与转发相同的出站链路
    const res = await api.post<{ ok: boolean; icon: string; error?: string }>(
      '/channels/icon/preview',
      { icon: '', base_url: form.base_url.trim(), proxy_id: form.proxy_id || 0 }
    )
    if (res.ok) {
      form.icon = res.icon
      message.success('已获取图标，保存后生效')
      iconPanelOpen.value = false
    } else {
      modal.warning({ title: '没能从上游取到图标', content: res.error || '未知原因', width: modalWidth(520) })
    }
  } catch (e: any) {
    message.error(e.message)
  } finally {
    iconFetching.value = false
  }
}

// 往渠道发一句 "hi"：后端用真实转发链路（协议转换、鉴权、代理）发一次最小请求。
// 结果的展示方式跟着结果走 —— 成功一条 message 就够，
// 失败要用 Modal：上游的错误信息往往有几十个字，一闪而过读不完
const testingId = ref(0)

interface ChannelTestResult {
  ok: boolean
  status_code?: number
  latency_ms: number
  model?: string
  upstream_model?: string
  key_id?: number
  attempted_key_ids?: number[]
  protocol?: string
  reply?: string
  finish_reason?: string
  error?: string
}

// ---- 测试连通性：先选凭据与模型，再测 ----
//
// 测试必须能指定上游密钥（POST /channels/:id/test { key_id, model, prompt }）：
// 多密钥渠道里不同密钥的模型范围不同，不选凭据就说不清测的是哪一把。
// 模型下拉跟着所选凭据范围收窄（models:[] = 全部启用模型），与后端
// pickTestBinding 同口径；选「自动」时后端按优先级挑启用密钥。
const testModal = ref({
  open: false,
  row: null as ChannelRow | null,
  keyId: 0,
  keys: [] as ChannelKeyDraft[],
  bindings: [] as string[],
  model: '',
  prompt: '',
  options: [] as string[],
  loadingModels: false,
})

const testKeyChoices = computed(() => {
  const list = [{ value: 0, label: '自动（模型不存在时按优先级换密钥）' }]
  for (const k of testModal.value.keys || []) {
    const id = Number(k.id) || 0
    if (id <= 0) continue
    const name = (k.name || '').trim() || '未命名密钥'
    const parts = [name, protocolLabel(k.protocol || testModal.value.row?.protocol || '')]
    if (k.enabled === false) parts.push('停用')
    if ((Number(k.cooldown_ms) || 0) > 0) {
      parts.push('加载时冷却 ' + Math.ceil(Number(k.cooldown_ms) / 1000) + 's')
    }
    parts.push((k.models || []).length ? '限定 ' + (k.models || []).length + ' 个模型' : '全部模型')
    list.push({ value: id, label: parts.join(' · ') })
  }
  return list
})

function applyTestKey(keyId: number) {
  const m = testModal.value
  m.keyId = Number(keyId) || 0
  m.options = testableModels(m.bindings, m.keys, m.keyId)
  if (!m.options.some((x) => x === m.model)) m.model = m.options[0] || ''
}

const latestPings = ref<Record<number, { latency: number; ok: boolean }>>({})

function rttClass(ms: number) {
  if (ms < 500) return 'is-fast'
  if (ms < 1500) return 'is-mid'
  return 'is-slow'
}

async function openTest(row: ChannelRow) {
  if (testingId.value !== 0) {
    message.info('上一项测试还在进行中，请稍候')
    return
  }
  testModal.value = {
    open: true,
    row,
    keyId: 0,
    keys: normaliseKeyDrafts(row.keys || []),
    bindings: [],
    model: '',
    prompt: '',
    options: [],
    loadingModels: true
  }
  const opened = testModal.value
  try {
    const [modelsRes, keysRes] = await Promise.all([
      api.get<{ items: ChannelBinding[] }>('/channels/' + row.id + '/models'),
      api.get<{ items: ChannelKeyDraft[] }>('/channels/' + row.id + '/keys')
    ])
    // 弹窗在拉取期间被关掉/换了一行：旧结果不能再写到当前弹窗上
    if (testModal.value !== opened || !opened.open) return
    const enabled = (modelsRes.items || []).filter((b) => b.enabled).map((b) => b.public_name)
    const keys = normaliseKeyDrafts(keysRes.items || [])
    testModal.value.bindings = enabled
    testModal.value.keys = keys
    testModal.value.options = testableModels(enabled, keys, 0)
    testModal.value.model = testModal.value.options[0] || ''
  } catch (e: any) {
    if (testModal.value === opened && opened.open) {
      message.error(e.message)
      testModal.value.open = false
    }
  } finally {
    if (testModal.value === opened) opened.loadingModels = false
  }
}

async function runTest() {
  const m = testModal.value
  const row = m.row
  if (!row || m.loadingModels || !m.options.includes(m.model)) return
  // 只挡同一行：原来用 if (testingId.value) return 会让「A 行在测时点 B 行」
  // 被静默吞掉 —— 按钮看起来点了没反应。现在 B 行按钮是 disabled 的，
  // 这里再兜一层只防同一行的重复提交。
  if (testingId.value === row.id) return
  if (testingId.value) {
    message.info('上一项测试还在进行中，请稍候')
    return
  }
  testingId.value = row.id
  try {
    const res = await api.post<ChannelTestResult>('/channels/' + row.id + '/test', {
      key_id: m.keyId || 0,
      model: m.model,
      prompt: m.prompt.trim()
    })
    const keyName = (id: number) => m.keys.find(k => k.id === id)?.name || `#${id}`
    const ids = res.attempted_key_ids || (res.key_id ? [res.key_id] : [])
    const detail = [ids.map(keyName).join(' → '), protocolLabel(res.protocol || row.protocol)].filter(Boolean).join(' · ')
    const modelDetail = '模型：' + (res.model || '-') + (res.upstream_model && res.upstream_model !== res.model ? ' → ' + res.upstream_model : '')
    // 停用的渠道也允许测：排查与「先调好再启用」都要用到。
    // 但必须说清楚这次成功不等于已经生效，否则会以为改完就能用了
    const disabledHint = row.enabled ? null : '这条渠道当前是停用状态，测通也不会参与路由；要让它生效请点「启用」'
    if (res.ok) {
      latestPings.value[row.id] = { latency: res.latency_ms, ok: true }
      modal.success({
        title: row.name + ' 连通正常（' + res.latency_ms + ' ms）',
        content: h('div', [
          h('div', '上游：' + detail),
          h('div', modelDetail),
          h('div', res.reply
            ? '回复：' + res.reply
            // 正文为空时把 finish_reason 带出来：length = 输出预算被思考吃光,
            // 空字符串 = 上游真的一个字都没给,两种情况该排查的方向不同
            : '上游返回 ' + (res.status_code || 200) + '，但没有正文' +
              (res.finish_reason ? '（finish_reason: ' + res.finish_reason + '）' : '（推理型模型可能把内容放在 reasoning 里）')),
          // 颜色走令牌（h() 渲染进 portal 的元素仍继承 :root 变量）：
          // 写死 #d46b08 在白底上只有 3.55:1，不达 AA
          disabledHint ? h('div', { style: 'margin-top:8px;color:var(--text-amber)' }, disabledHint) : null
        ])
      })
    } else {
      latestPings.value[row.id] = { latency: 0, ok: false }
      modal.error({
        title: row.name + ' 连通失败' + (res.status_code ? '（HTTP ' + res.status_code + '）' : ''),
        content: h('div', [h('div', '上游：' + detail), h('div', modelDetail), h('div', res.error || '未知错误')]),
        width: modalWidth(560)
      })
    }
    // 后端会把这次结果写进 health_status，列表要跟着刷新
    await load()
    testModal.value.open = false
  } catch (e: any) {
    message.error(e.message)
  } finally {
    testingId.value = 0
  }
}

// 启用 / 禁用渠道：与编辑弹窗里那个开关是同一个字段。
//
// 这一列同时承担了两件事：能不能改（是否启用）、以及改完是不是真的有用
// （最近一次探测的结果）。原来这两件事分在两处 —— 状态列一个标签、
// 操作列一个「启用/禁用」，同一个字段两个入口，操作列还被占去一格。
//
// 健康状态没有丢，只是挪进了开关的 tooltip：正常/未探测是常态，不值得每行
// 都摊开文字；而「异常」必须一眼看见，所以额外给一个图标（形状 + 颜色，
// 不靠颜色单独表意）。点开图表就能看到最近一次的错误原文。
type HealthInfo = { text: string; degraded: boolean }

// 健康提示的口径分两层：
//   - runtime（转发内核的运行期状态）回答「此刻能不能被路由到」——
//     冷却中的渠道即使 health_status 还是 healthy 也不接活，它优先级最高；
//   - health_status（最近一次探测/转发的落库结果）回答「最近一次是成功还是失败」。
// 以前只有后半层：熔断机制一直在生效，但界面上没有任何解释 ——
// 用户只会看到「请求怎么绕开了这条渠道」，答案其实一直存在于内存里。
function healthInfo(row: Channel): HealthInfo {
  const rt = row.runtime
  if (rt && rt.cooldown_ms > 0) {
    const sec = Math.ceil(rt.cooldown_ms / 1000)
    const cause = rt.fail_streak >= 3 ? '连续失败' : '上游限流/故障'
    return { text: `熔断冷却中（剩 ${sec} 秒，${cause} ${rt.fail_streak} 次），期间请求自动绕开`, degraded: true }
  }
  if (row.health_status === 'degraded') {
    const streak = rt?.fail_streak ?? 0
    return { text: streak > 0 ? `最近转发失败（连击 ${streak} 次）` : '最近一次探测/转发异常', degraded: true }
  }
  if (row.health_status === 'healthy') return { text: '最近一次探测/转发正常', degraded: false }
  return { text: '还没探测过', degraded: false }
}

function fmtCheckedAt(v: string | null | undefined) {
  // 悬停提示里的精确时刻，与全站统一口径（原来 toLocaleString 是斜杠分隔）
  return v ? fmtTime(v) : ''
}

// 最近调用显示成「多久以前」而不是时刻：扫一眼列表要判断的是
// 「这条渠道还在不在干活」，相对时间一眼就能比出哪条是活的、哪条是陈的，
// 而一串时刻得先在脑子里做减法。精确时刻放在悬停提示里（见模板）。
// 超过一周就不再说「几天前」了，那时候「具体哪天」比「大概多久」有用。
//
// 这个文案是「加载时刻」的快照：页面开着不动，它不会自己变旧为新的。
// 列表本来就靠「刷新」拉取，没有为这一列单独挂定时器 —— 那会让表格
// 每隔一段时间重渲染一次，而拖拽排序正依赖着 DOM 的稳定。
function fmtAgo(v: string | null | undefined) {
  if (!v) return '—'
  const d = new Date(v)
  if (isNaN(d.getTime())) return '—'
  const sec = Math.floor((Date.now() - d.getTime()) / 1000)
  // 时钟回拨或服务端时间略快时会出现负数，按「刚刚」处理，不显示「-3 秒前」
  if (sec < 60) return '刚刚'
  if (sec < 3600) return Math.floor(sec / 60) + ' 分钟前'
  if (sec < 86400) return Math.floor(sec / 3600) + ' 小时前'
  if (sec < 7 * 86400) return Math.floor(sec / 86400) + ' 天前'
  return pad2(d.getMonth() + 1) + '-' + pad2(d.getDate()) + ' ' + pad2(d.getHours()) + ':' + pad2(d.getMinutes())
}

/** 开关的悬停说明：说清当前状态、以及这个状态意味着什么。 */
function enableTip(row: Channel) {
  if (!row.enabled) return ['已停用：不参与任何路由', '打开开关即可重新接回流量']
  const lines: string[] = []
  // 运行期状态排最前：它决定「下一发会不会打到这条渠道」，比探测结果更急
  const rt = row.runtime
  if (rt) {
    if (rt.cooldown_ms > 0) {
      lines.push(`熔断冷却中：剩余 ${Math.ceil(rt.cooldown_ms / 1000)} 秒（期间请求自动绕开）`)
    }
    if (rt.fail_streak > 0) lines.push(`连续失败：${rt.fail_streak} 次`)
    if (rt.inflight > 0) lines.push(`在途请求：${rt.inflight} 个`)
    if (rt.latency_ms > 0) lines.push(`平滑首字延迟：约 ${Math.round(rt.latency_ms)} ms`)
  }
  const h = healthInfo(row)
  lines.push('已启用 · ' + h.text)
  if (row.last_error) lines.push('最近错误：' + row.last_error)
  const at = fmtCheckedAt(row.last_checked_at)
  if (at) lines.push('探测时间：' + at)
  if (!row.last_checked_at) lines.push('点「测试」可以验证它是否真的能连上上游')
  return lines
}

// 正在切换的渠道 id。切换期间开关显示 loading：这是要走一次网络请求的写操作，
// 没有反馈的话用户会以为没点上而反复点。
const togglingId = ref(0)

// 切完立刻改本地值（乐观更新），再落库。
//
// 不等接口返回再刷新：开关是纯视觉的即时控件，先转过去再回滚才符合直觉；
// 反过来（先不动、等接口回来再跳）会让开关看起来「点了没反应」。
// 失败时回滚成原值 —— 界面绝不能停在一个与库里不一致的位置上。
async function toggleChannel(row: ChannelRow, next: boolean) {
  // 与 testChannel 同理：只挡同一行，点别的行时给出提示而不是静默丢弃
  if (togglingId.value === row.id) return
  if (togglingId.value) {
    message.info('上一项操作还在进行中，请稍候')
    return
  }
  togglingId.value = row.id
  row.enabled = next
  try {
    await api.put('/channels/' + row.id, { enabled: next })
    message.success(next ? '已启用' : '已禁用，不再路由到这条渠道')
    // 后端会顺带更新 health_status 等字段，拉一次保持两边一致
    await load()
    // 整表重拉会把开关连行一起换掉，焦点因此掉回 body —— 找回同一行的同一个开关
    await nextTick()
    focusRowAction(tableWrap.value, row.id, '渠道 ' + row.name + ' 启用开关')
  } catch (e: any) {
    row.enabled = !next
    message.error(e.message)
  } finally {
    togglingId.value = 0
  }
}

// protocolLabel 把协议常量显示成选项里的中文/英文名，
// 列表里直接摊开 anthropic-messages 这种常量对用户没有意义
function keyCountOf(row: ChannelRow): number {
  return Number(row.key_count) || (row.keys || []).length || 0
}

function keyCoolingMs(row: ChannelRow): number {
  let ms = 0
  for (const k of row.keys || []) ms = Math.max(ms, Number(k.cooldown_ms) || 0)
  return ms
}

function keyListTip(row: ChannelRow): string {
  const keys = row.keys || []
  if (!keys.length) return '没有密钥摘要，请刷新列表'
  const lines: string[] = []
  for (const k of keys) {
    const name = (k.name || '').trim() || '未命名密钥'
    const scope = !Array.isArray(k.models) ? '范围无效' : k.models.length ? '限定 ' + (k.models || []).length + ' 个模型' : '全部模型'
    const parts = [name, protocolLabel(k.protocol || row.protocol), k.enabled === false ? '停用' : '启用', scope]
    if ((Number(k.cooldown_ms) || 0) > 0) {
      parts.push('加载时冷却 ' + Math.ceil(Number(k.cooldown_ms) / 1000) + ' 秒')
    }
    lines.push(parts.join(' · '))
  }
  return lines.join('；')
}

function modelListTip(row: ChannelRow): string {
  const names = row.models || []
  if (!names.length) return '当前没有可路由模型：白名单为空，或启用密钥的模型范围都没覆盖到'
  return '可路由模型（启用白名单中有启用密钥覆盖的模型）：' + names.join('、')
}

function activeProtocols(row: ChannelRow) {
  const effective = (row.keys || []).filter(k => k.enabled).map(k => k.protocol || row.protocol)
  return [...new Set(effective.length ? effective : [row.protocol])].map(protocolLabel)
}

function protocolLabel(value: string) {
  return PROTOCOLS.find((p) => p.value === value)?.label ?? value
}

// 表格容器的 ref：行级操作（删除）之后焦点往哪儿去的落点（见 utils/focusRow）。
// （渠道的拖拽排序已随分组一起移除：转发顺序由密钥的每模型渠道配置决定，
//  渠道本身不再有优先级序号。）
const tableWrap = ref<HTMLElement | null>(null)

// ---- 渠道健康事件的实时推送 ----
//
// 熔断发生时后端经 live 推 channel_health 帧：这里做两件事 ——
// 就地改内存里那一行的 runtime/health_status（不重取列表：拖拽排序
// 依赖 DOM 稳定，列表接口又带一堆聚合，能不动就不动），以及弹一次提示。
// 恢复事件不弹窗：治好病不用敲锣，列表上的红点消失就足够了。
type ChannelHealthEvent = {
  channel_id: number
  channel_name: string
  kind: 'cooldown' | 'auto_cooldown' | 'recovered'
  reason: string
  until: string
}
let lastHealthToast = { key: 0, at: 0 }

onLive('channel_health', (data: ChannelHealthEvent) => {
  const row = rows.value.find((r) => r.id === data.channel_id)
  if (row) {
    if (data.kind === 'recovered') {
      row.health_status = 'healthy'
      if (row.runtime) {
        row.runtime.cooldown_ms = 0
        row.runtime.fail_streak = 0
      }
    } else {
      row.health_status = 'degraded'
      const rt = row.runtime || (row.runtime = { cooldown_ms: 0, fail_streak: 0, latency_ms: 0, inflight: 0 })
      rt.cooldown_ms = Math.max(0, new Date(data.until).getTime() - Date.now())
      // 事件没带连击数：自动熔断必为阈值 3，上游冷却至少 1 次
      rt.fail_streak = data.kind === 'auto_cooldown' ? Math.max(rt.fail_streak, 3) : Math.max(rt.fail_streak, 1)
    }
  }
  if (data.kind !== 'recovered') {
    const what = data.kind === 'auto_cooldown' ? '连续失败，自动熔断 60 秒' : '上游异常，暂时冷却'
    const now = Date.now()
    // 节流：同一渠道 10 秒内不重复弹（冷却中的渠道可能反复触发后端事件去重
    // 之外的场景，比如手动恢复后又立刻失败）
    if (lastHealthToast.key === data.channel_id && now - lastHealthToast.at < 10000) return
    lastHealthToast = { key: data.channel_id, at: now }
    message.warning(`渠道「${data.channel_name || '#' + data.channel_id}」${what}：${data.reason}`)
  }
})

onMounted(async () => {
  await load()
})
</script>

<template>
  <div class="manage-container">
    <section class="panel manage-panel">
      <div class="manage-toolbar">
        <div class="toolbar-left">
          <a-button type="primary" @click="openCreate"><PlusOutlined /> 新建渠道</a-button>
          <!-- 图标化与看板/代理页的工具栏统一：位置固定后图标即可辨认 -->
          <a-button :loading="loading" title="刷新（快捷键 R）" aria-label="刷新" aria-keyshortcuts="r" @click="load">
            <ReloadOutlined />
          </a-button>
        </div>
        <div class="toolbar-spacer" />
        <!-- 本地搜索（2026-10-11）：渠道是最容易变多的一张表，
             而「哪个渠道能用 glm」「哪条渠道里有 1.2.3.4」都靠它。 -->
        <a-input
          v-model:value="q"
          class="toolbar-search"
          placeholder="搜索渠道名 / 模型 / 代理"
          allow-clear
          aria-label="搜索渠道"
          aria-keyshortcuts="/"
        >
          <template #prefix><SearchOutlined aria-hidden="true" /></template>
        </a-input>
        <span class="toolbar-hint">
          <template v-if="q.trim()">找到 {{ matchCount }} 个 / 共 {{ rows.length }} 个</template>
          <template v-else>共 {{ rows.length }} 个渠道</template>
        </span>
      </div>

      <!-- has-data 用**未筛选**的 rows.length（2026-10-11 修）：原来传的是
           visibleRows.length，于是「筛到无结果」会被 DataState 当成
           「一条数据都没有」—— 它会给一块「还没有渠道」的空态面板，
           而不是表格自带的（更准确的）空态。
           筛选是**视图**，不是数据有没有来；这两件事必须分开。 -->
      <DataState
        :error="loadError"
        :has-data="rows.length > 0"
        :loading="loading"
        title="渠道列表加载失败"
        @retry="load"
      >
      <!-- 表格外层只为一件事存在：给「删掉一行之后焦点往哪儿去」一个落点。
           tabindex="-1" 让它可被程序化聚焦但不进 Tab 序 —— 没有它的话，
           焦点会掉回 body，键盘用户要从页面顶部重新 Tab 一遍（见 utils/focusRow）。 -->
      <div ref="tableWrap" tabindex="-1">
      <!-- scroll.x 必须不小于各列宽度之和：声明偏小时，固定在右侧的
           「操作」列会盖住左边最后一列，表现为表头被截断、内容被压住。
           反过来偏大也不行 —— antd 会把多出来的宽度摊到各列上，
           于是「声明值」和实际渲染宽度对不上，量出来的数就没法用来核对。
           937 = 各列宽度之和（名称 210 + 模型 200 + 上游协议 125
           + 最近调用 174 + 启用 78 + 操作 150）。
           名称 170 -> 210 是因为名称后面加了「代理」胶囊：胶囊约 42px，
           原来那 170 减去图标与两处间距只剩 126px，长一点的渠道名会被挤成省略号。
           「最近调用」占的就是原来「地址」那 174。
           原来的「顺序 44（拖拽手柄）」与「分组 110」两列随分组功能一起移除：
           转发顺序由密钥的每模型渠道配置决定，渠道不再有优先级序号。
           操作列 240 -> 150 是这一版：四个动作从「图标 + 文字」改成纯图标按钮，
           每个 28px、间距 4px，连同单元格内边距一共只要 140px。
           原来那 240 仍不足以装下四个带文字的按钮，而**固定列装不下时不会换行、
           也不会自己被截断**，多出来的部分直接溢出到表格右边界之外 ——
           用户看到的就是「删除」飘在列外。缩短到实际需要之后，
           表格总宽回到 1440 视口下的容器宽度（1182）以内，横向滚动消失。 -->
      <a-table
        :data-source="pagedRows"
        :loading="loading"
        :pagination="pagination"
        row-key="id"
        size="small"
        :scroll="{ x: 937 }"
      >
        <template #emptyText>
          <EmptyState size="sm" text="还没有渠道">
            <template #action>
              <a-button type="primary" @click="openCreate"><PlusOutlined /> 新建渠道</a-button>
            </template>
          </EmptyState>
        </template>
        <a-table-column title="名称" :width="210">
          <template #default="{ record }">
            <div class="chan-title">
              <!-- 生命灯：绿呼吸=正常 / 橙闪=有失败 / 橙环收缩=冷却倒计时 /
                   灰=停用。runtime 数据来自列表快照与 channel_health 推送，
                   本组件内自己倒数，不用等下一次刷新 -->
              <ChannelLifeDot
                :enabled="record.enabled"
                :health="record.health_status"
                :runtime="record.runtime"
              />
              <ChannelIcon :name="record.name" :icon="record.icon" :size="20" />
              <!-- 名称带 title：加了「代理」胶囊之后这一格更挤，长名字会被
                   省略号截掉，截掉的部分要能悬停看到 -->
              <span class="chan-name" :title="record.name">{{ record.name }}</span>
              <!-- 走了代理的渠道要能一眼看出来：排查「为什么这条渠道的错误
                   和别的渠道不一样」时，第一件事就是确认它的出口。
                   只挂一个「代理」胶囊，不再写「经 XXX 代理」：代理名一长
                   就把名称挤成两行，而这里要回答的只是「有没有走代理」，
                   具体是哪条代理放 title 里，悬停可见。 -->
              <span
                v-if="proxyName(record.proxy_id)"
                class="proxy-tag"
                :title="'经 ' + proxyName(record.proxy_id) + ' 代理'"
              >代理</span>
              <!-- 多密钥/密钥冷却的紧凑提示：详情放 tooltip（含每把密钥的范围与
                   加载时冷却剩余）。单密钥且无冷却时不占宽度 -->
              <span
                v-if="keyCountOf(record) > 1 || keyCoolingMs(record) > 0"
                class="proxy-tag key-hint-tag"
                :class="{ 'is-cool': keyCoolingMs(record) > 0 }"
                :title="keyListTip(record)"
              >{{ keyCoolingMs(record) > 0 ? '密钥冷却 ' + Math.ceil(keyCoolingMs(record) / 1000) + 's' : keyCountOf(record) + ' 密钥' }}</span>
            </div>
          </template>
        </a-table-column>
        <a-table-column title="模型" :width="200" ellipsis>
          <template #default="{ record }">
            <!-- 白名单是模型存在的唯一依据，「一条都没有」必须显眼：
                 这种渠道看着一切正常，实际任何请求都不会路由到它 -->
            <span v-if="!record.model_count" class="unassigned">未配置模型</span>
            <!-- 列宽有限，装不下的模型名走省略号，完整清单与口径放 title（悬停可见）：
                 模型目录现在只存在于这些白名单里，列表是最常用的查看入口 -->
            <span v-else class="model-names" :title="modelListTip(record)">
              <!-- 模型名先截断，给后面的状态标记让位：这一列只有 200px，
                   名字长起来会把标记整个挤出单元格（单元格是 ellipsis 的，
                   溢出的部分直接看不见）。完整清单在悬停的 title 里 -->
              <span class="model-names-text">{{ (record.models || []).join('、') }}</span>
              <span v-if="record.unpriced_count" class="unpriced-hint">
                {{ record.unpriced_count }} 个未匹配
              </span>
            </span>
          </template>
        </a-table-column>
        <a-table-column title="上游协议" :width="125">
          <template #default="{ record }">
            <!-- 这一列装不下完整名字：最长的「OpenAI Chat Completions」单行要 171px，
                 而列实际只有 129px，不处理就折成两行、把每一行都从 40 顶到 60
                 （其它页的行高都是 40）。用省略号截住，完整名字放 title 悬停可见。
                 用行内块自己截，而不是给列加 ellipsis：单元格是居中的，
                 直接在居中文本上截会在左右两边各切一刀，看不出哪里被截了。 -->
            <span class="proto-name" :title="activeProtocols(record).join('、')">
              {{ activeProtocols(record).length > 1 ? `${activeProtocols(record).length} 种协议` : activeProtocols(record)[0] }}
            </span>
          </template>
        </a-table-column>
        <a-table-column title="最近调用" :width="174">
          <template #default="{ record }">
            <!-- 最近调用 = 这条渠道最近一次真的承接了请求（故障转移跳过的
                 尝试不算，它们没落 channel_id）。这一列回答的是「这条渠道
                 是不是还在干活」：备份渠道、被停用的渠道、白名单配错的渠道
                 都会长时间停在同一时刻或干脆没有记录 -->
            <a-tooltip v-if="record.last_used_at">
              <template #title>
                {{ fmtTime(record.last_used_at) }}
                <br />
                这条渠道最近一次承接请求的时间
              </template>
              <span class="last-used">{{ fmtAgo(record.last_used_at) }}</span>
            </a-tooltip>
            <!-- 没有记录不给「从未调用」这种断言：日志过了保留期会被自动清理，
                 那时这里也是空的，说成「从未」就是在编事实 -->
            <a-tooltip v-else>
              <template #title>
                请求日志里没有这条渠道的记录。
                <br />
                可能是一直没被用上，也可能是调用早于日志保留期已被清理
              </template>
              <span class="last-used none">无记录</span>
            </a-tooltip>
          </template>
        </a-table-column>
        <a-table-column title="启用" :width="78">
          <template #default="{ record }">
            <a-tooltip>
              <template #title>
                <div v-for="(line, i) in enableTip(record)" :key="i">{{ line }}</div>
              </template>
              <span class="enable-cell">
                <!-- aria-label 不能省（2026-10-11）：antd 的 Switch 渲染成
                     <button role="switch">，没有可访问名时读屏只会念「开关，已开启」——
                     哪条渠道的开关、开着意味着什么，全都读不到。
                     名字**不随状态变**（不写成「启用/停用 X」）：开关的语义是
                     role=switch + aria-checked，名字描述的是「这个控件管什么」，
                     状态由 checked 表达。名字随状态变会让读屏在切换后念出一个
                     不同的控件名，用户以为是另一个开关。
                     它同时是焦点归还（utils/focusRow）用来认「同一行的同一个动作」的锚。 -->
                <a-switch
                  size="small"
                  :checked="record.enabled"
                  :loading="togglingId === record.id"
                  :disabled="togglingId !== 0 && togglingId !== record.id"
                  :aria-label="'渠道 ' + record.name + ' 启用开关'"
                  @change="(v: any) => toggleChannel(record, !!v)"
                />
                <!-- 熔断冷却中：电磁断路器微标（方案 1） -->
                <span
                  v-if="record.enabled && record.runtime && record.runtime.cooldown_ms > 0"
                  class="cooldown-tripper"
                  :title="`电磁断路器熔断保护中：剩余 ${Math.ceil(record.runtime.cooldown_ms / 1000)} 秒自愈（期间流量自动由下游备选渠道接管）`"
                >
                  <span class="tripper-icon" aria-hidden="true">⚡</span>
                  <span class="tripper-text">{{ Math.ceil(record.runtime.cooldown_ms / 1000) }}s 熔断</span>
                </span>
                <!-- 异常才额外给一个警告图标 -->
                <WarningOutlined
                  v-else-if="record.enabled && healthInfo(record).degraded"
                  class="health-warn"
                />
              </span>
            </a-tooltip>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="150" fixed="right">
          <template #default="{ record }">
            <!-- 四个动作改成图标按钮。
                 原来每个动作都是「图标 + 文字」的 link 按钮，四项合计要 240px
                 上下，而这一列是 fixed="right"：列宽装不下时固定列既不会换行
                 也不会自己被截断，多出来的部分只能溢出到表格右边界之外 ——
                 表现就是最后一个「删除」飘在列外，越窄的窗口越明显。
                 图标按钮每个 28px，四个加间距一共 124px，列宽 150 就够，
                 表格总宽也跟着回到容器宽度以内（见上方 scroll.x 的注释）。

                 代价是「哪个图标是哪个动作」不再写在脸上，所以每个按钮都配
                 tooltip，并给 :aria-label 让读屏念得出动作名 —— 图标按钮没有
                 可见文字，这两件事是可访问性的下限，不是可选项。
                 统一仍用 a-button（不是裸 <button>）：它自带 :disabled 的
                 阻止点击与 :loading 的转圈，测试中的反馈就落在这个转圈上。 -->
            <a-space :size="4">
              <a-tooltip title="测试连通性：选一个模型，向上游发一个最小请求">
                <a-button
                  class="table-icon-btn btn-test-channel"
                  type="text"
                  size="small"
                  :loading="testingId === record.id"
                  :disabled="testingId !== 0 && testingId !== record.id"
                  :aria-label="'测试渠道 ' + record.name"
                  @click="openTest(record)"
                >
                  <ThunderboltOutlined />
                </a-button>
              </a-tooltip>
              <span
                v-if="latestPings[record.id]"
                class="rtt-badge"
                :class="latestPings[record.id].ok ? rttClass(latestPings[record.id].latency) : 'is-fail'"
                :title="'最近探测 RTT：' + latestPings[record.id].latency + ' ms'"
              >
                <template v-if="latestPings[record.id].ok">{{ latestPings[record.id].latency }}ms</template>
                <template v-else>✕ 失败</template>
              </span>
              <a-tooltip title="编辑渠道">
                <a-button
                  class="table-icon-btn"
                  type="text"
                  size="small"
                  :aria-label="'编辑渠道 ' + record.name"
                  @click="openEdit(record)"
                >
                  <EditOutlined />
                </a-button>
              </a-tooltip>
              <a-tooltip title="复制渠道：连同密钥与模型白名单复制一份（副本默认停用）">
                <a-button
                  class="table-icon-btn"
                  type="text"
                  size="small"
                  :loading="duplicatingId === record.id"
                  :disabled="duplicatingId !== 0 && duplicatingId !== record.id"
                  :aria-label="'复制渠道 ' + record.name"
                  @click="confirmDuplicate(record)"
                >
                  <CopyOutlined />
                </a-button>
              </a-tooltip>
              <a-tooltip title="删除渠道">
                <a-button
                  class="table-icon-btn is-danger"
                  type="text"
                  size="small"
                  :aria-label="'删除渠道 ' + record.name"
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
      v-model:open="modalOpen"
      :title="title"
      class="channel-edit-modal"
      :confirm-loading="saving"
      :ok-button-props="{ disabled: editLoading || !!editError }"
      :width="modalWidth(860)"
      centered
      ok-text="保存"
      :mask-closable="false"
      @ok="save"
      @cancel="dirty.guardCancel"
    >
      <a-spin v-if="editLoading" tip="正在读取渠道配置…"><div style="height: 120px" /></a-spin>
      <a-alert v-else-if="editError" type="error" show-icon :message="editError">
        <template #action><a-button size="small" @click="editing && openEdit(editing)">重新加载</a-button></template>
      </a-alert>
      <a-form v-else ref="formRef" :model="form" :rules="rules" layout="vertical" class="channel-form">
        <section class="channel-basics" aria-label="基础配置">
          <header class="basics-heading">
            <h3>基础配置</h3>
            <template v-if="editing">
              <span class="channel-anchor-id mono">#{{ editing.id }}</span>
              <a-button size="small" class="live-probe-btn" title="测试已保存的渠道配置"
                :loading="testingId === editing.id" :disabled="testingId !== 0 && testingId !== editing.id"
                @click="openTest(editing)"><ThunderboltOutlined />测试已保存配置</a-button>
            </template>
            <a-select v-else class="preset-select" placeholder="从模板填入" aria-label="选择上游模板"
              :value="null" :dropdown-match-select-width="false"
              :options="UPSTREAM_PRESETS.map((p, i) => ({ value: i, label: p.label }))"
              @select="(i: unknown) => applyUpstreamPreset(UPSTREAM_PRESETS[Number(i)])" />
          </header>
          <div class="base-fields">
            <a-form-item label="渠道名称" name="name">
              <div class="channel-name-row">
                <a-popover
                  v-model:open="iconPanelOpen"
                  trigger="click"
                  placement="bottomLeft"
                  overlay-class-name="channel-icon-popover"
                >
                  <button
                    ref="iconBtn"
                    type="button"
                    class="channel-icon-btn"
                    title="设置渠道图标"
                    :aria-label="form.icon ? '编辑渠道图标（当前已设置）' : '设置渠道图标'"
                    aria-haspopup="dialog"
                    :aria-expanded="iconPanelOpen"
                  >
                    <ChannelIcon :name="form.name" :icon="form.icon" :size="24" />
                  </button>
                  <template #content>
                    <div ref="iconPanel" class="channel-icon-panel" role="dialog" aria-label="渠道图标">
                      <div class="channel-icon-panel-row">
                        <ChannelIcon :name="form.name" :icon="form.icon" :size="26" />
                        <div class="channel-icon-panel-input">
                          <a-input
                            v-model:value="form.icon"
                            placeholder="图片地址 / data URI / emoji"
                            allow-clear
                            aria-label="渠道图标"
                            style="width: 100%"
                          />
                        </div>
                      </div>
                      <div class="channel-icon-panel-actions">
                        <a-button size="small" :loading="iconFetching" @click="fetchIcon">
                          <CloudDownloadOutlined /> 从上游获取
                        </a-button>
                      </div>
                    </div>
                  </template>
                </a-popover>
                <div class="channel-name-input">
                  <a-input v-model:value="form.name" placeholder="例如 ohub-deepseek" />
                </div>
              </div>
            </a-form-item>
            <a-form-item required>
              <template #label>
                默认上游协议
                <a-tooltip title="密钥选择「跟随渠道」时使用此协议。">
                  <InfoCircleOutlined class="label-hint" />
                </a-tooltip>
              </template>
              <a-select v-model:value="form.protocol" :options="PROTOCOLS" />
            </a-form-item>
            <a-form-item name="base_url">
              <template #label>
                上游地址
                <a-tooltip title="填到 /v1 或只填域名都行，转发时会按所选协议补全路径。">
                  <InfoCircleOutlined class="label-hint" />
                </a-tooltip>
              </template>
              <a-input v-model:value="form.base_url" placeholder="https://api.example.com/v1" @blur="onBaseUrlBlur" />
            </a-form-item>
            <a-form-item class="base-proxy">
              <template #label>
                出站代理
                <a-tooltip title="代理不可用时请求直接失败，不会悄悄改成直连。">
                  <InfoCircleOutlined class="label-hint" />
                </a-tooltip>
              </template>
              <a-select v-model:value="form.proxy_id">
                <a-select-option :value="0">直连（不使用代理）</a-select-option>
                <a-select-option v-for="p in proxies" :key="p.id" :value="p.id">
                  {{ p.name }}（{{ p.protocol }}://{{ p.host }}:{{ p.port }}）{{ p.enabled ? '' : ' · 已停用' }}
                </a-select-option>
              </a-select>
            </a-form-item>
            <a-form-item class="base-limit">
              <template #label>
                并发上限
                <a-tooltip title="同时发往这条上游的请求数上限；0 表示不限制。">
                  <InfoCircleOutlined class="label-hint" />
                </a-tooltip>
              </template>
              <a-input-number v-model:value="form.max_concurrency" :min="0" style="width: 100%" />
            </a-form-item>
          </div>
        </section>
        <ChannelKeysEditor v-model="form.keys" :channel-protocol="form.protocol" :show-errors="showKeyErrors"
          :model-options="form.models.map(m => m.public_name).filter(Boolean)" />
        <section class="channel-models" aria-label="模型列表">
          <ModelWhitelistEditor
            v-model:items="form.models"
            :channel-id="editing?.id"
            :keys="form.keys"
            :discover-config="{ base_url: form.base_url, protocol: form.protocol, proxy_id: form.proxy_id || 0 }"
            :saved-config-unchanged="savedConfigUnchanged"
          />
        </section>
      </a-form>
    </a-modal>

    <!-- 测试连通性：先选模型。下拉只列启用中的白名单条目 —— 停用的条目
         测了也不作数；提示词可选，留空用后端默认的 "hi"。没有启用模型时
         禁用开始按钮并给出指引（与后端 pickTestBinding 的报错同一句话）。

         mask-closable="false" 与另外两个弹窗一致（2026-10-11）：这个弹窗里
         用户已经选好了模型、可能还敲了一段提示词，点到遮罩上就整个丢掉 ——
         而遮罩是屏幕上一大片区域，误触概率不低。
         keyboard（Esc）只在**测试进行中**关掉：这时确定按钮正在转圈，
         关掉弹窗会让「正在测」的进度消失，而请求还在跑，
         几秒后突然弹出一个结果框，用户已经不记得自己点过什么了。
         测试结束后 Esc 恢复 —— 「测试中不许退出」不等于「这个弹窗关不掉」。 -->
    <a-modal
      v-model:open="testModal.open"
      :title="'测试连通性 · ' + (testModal.row?.name || '')"
      :width="modalWidth(440)"
      :ok-text="'开始测试'"
      :ok-button-props="{ disabled: !testModal.model }"
      :confirm-loading="testingId !== 0"
      :mask-closable="false"
      :keyboard="testingId === 0"
      @ok="runTest"
    >
      <a-form layout="vertical" style="margin-top: 12px">
        <a-form-item label="测试凭据">
          <a-select
            :value="testModal.keyId"
            :options="testKeyChoices"
            :loading="testModal.loadingModels"
            :disabled="testModal.loadingModels || testingId !== 0"
            placeholder="自动（模型不存在时按优先级换密钥）"
            aria-label="测试使用的上游密钥"
            @update:value="(v: any) => applyTestKey(Number(v) || 0)"
          />
        </a-form-item>
        <a-form-item label="测试模型" required>
          <a-select
            v-model:value="testModal.model"
            :options="testModal.options.map((o) => ({ value: o, label: o }))"
            :loading="testModal.loadingModels"
            :disabled="testModal.loadingModels || testingId !== 0"
            placeholder="选择该凭据范围内启用中的模型"
            show-search
          />
        </a-form-item>
        <a-form-item label="提示词（可选）">
          <a-input
            v-model:value="testModal.prompt"
            placeholder="留空用默认的 hi"
            :maxlength="200"
            allow-clear
          />
        </a-form-item>
      </a-form>
      <div v-if="!testModal.loadingModels && !testModal.options.length" class="muted">
        当前测试凭据范围内没有启用中的模型，请先调整模型白名单或密钥范围。
      </div>
    </a-modal>
    <!-- 批量管理战术悬浮舱（方案 7） -->
    <Transition name="dock-slide">
      <div v-if="filteredRows.length >= 2" class="tactical-dock" role="region" aria-label="批量管理战术舱">
        <div class="dock-content">
          <span class="dock-badge">已锁定 {{ filteredRows.length }} 渠道</span>
          <div class="dock-actions">
            <a-button
              type="primary"
              size="small"
              :loading="batch.running.value"
              @click="batch.run(filteredRows, true)"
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
.manage-toolbar {
  display: flex;
  align-items: center;
  gap: var(--gap);
  padding: var(--gap);
  min-height: 64px;
}
.toolbar-left { display: flex; gap: var(--gap); }
.toolbar-spacer { flex: 1; }
.toolbar-hint { color: var(--color-text-secondary); font-size: var(--font-size-md); }
/* 表单内容独立滚动，标题、保存按钮始终可见。 */
:global(.channel-edit-modal .ant-modal-content) { padding: 0; }
:global(.channel-edit-modal .ant-modal-header) { padding: 16px 20px; margin: 0; background: transparent; }
:global(.channel-edit-modal .ant-modal-body) { padding: 0 20px 16px; max-height: calc(100dvh - 152px); }
:global(.channel-edit-modal .ant-modal-footer) { margin: 0; padding: 12px 20px; border-top: 1px solid var(--color-border); }
.channel-form { display: grid; gap: 16px; grid-template-columns: minmax(0, 1fr); }
.channel-form :deep(.ant-form-item) { min-width: 0; margin-bottom: 0; }
.channel-form :deep(.ant-form-item-label) { padding-bottom: 4px; }
.channel-form :deep(.ant-form-item-label > label) { height: 20px; font-size: var(--font-size-md); }
.channel-basics { padding-bottom: 16px; border-bottom: 1px solid var(--color-border); }
.basics-heading { display: flex; align-items: center; gap: 8px; margin-bottom: 8px; min-height: 32px; flex-wrap: wrap; }
.basics-heading h3 { margin: 0; font-size: var(--font-size-panel); font-weight: 600; color: var(--color-text); }
.channel-anchor-id { font-size: var(--font-size-sm); color: var(--color-text-secondary); }
.live-probe-btn, .preset-select { margin-left: auto; }
.preset-select { width: 152px; }
.base-fields { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); gap: 12px; }
.base-fields > .base-proxy { grid-column: 2; grid-row: 2; margin-right: 132px; }
.base-fields > .base-limit { grid-column: 2; grid-row: 2; justify-self: end; width: 120px; }
@media (max-width: 768px) {
  .base-fields { grid-template-columns: minmax(0, 1fr) 104px; }
  .base-fields > * { grid-column: 1 / -1; }
  .base-fields > .base-proxy { grid-column: 1; grid-row: auto; margin-right: 0; }
  .base-fields > .base-limit { grid-column: 2; grid-row: auto; width: 100%; }
  :global(.channel-edit-modal .ant-modal-body) { padding-inline: 12px; }
}
/* 标签旁的 ⓘ：说明文字收进 tooltip 后，标签本身要给出「这里有说明」的线索。
   用小一号的次要色，别让它跟标签抢注意力 */
.label-hint {
  margin-left: 4px;
  font-size: var(--font-size-sm);
  color: var(--color-text-secondary);
  cursor: help;
}
/* 名称那一格：图标 + 名字 + 可选的「代理」胶囊。
   margin-bottom 跟着「经 xxx 代理」那行一起去掉：现在只有一行了 */
.chan-title { display: flex; align-items: center; gap: 6px; }
/* 渠道名称输入框 + 左侧紧凑图标选择器 */
.channel-name-row { display: flex; align-items: center; gap: 8px; min-width: 0; }
.channel-name-input { flex: 1; min-width: 0; }
.channel-icon-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  padding: 0;
  flex: none;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-control);
  background: var(--color-fg);
  cursor: var(--cursor-hand);
  transition: border-color 0.15s ease, box-shadow 0.15s ease;
}
.channel-icon-btn:hover,
.channel-icon-btn[aria-expanded='true'] {
  border-color: var(--color-primary);
  box-shadow: 0 2px 8px rgba(0, 0, 0, 0.12);
}
/* 图标编辑面板（popover 内容本体） */
.channel-icon-panel {
  width: 320px;
  max-width: 90vw;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.channel-icon-panel-row { display: flex; align-items: center; gap: 8px; }
.channel-icon-panel-input { flex: 1; min-width: 0; }
.channel-icon-panel-actions { display: flex; justify-content: flex-end; }
.chan-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
/* 「代理」胶囊：中性配色的小胶囊，与密钥页的 BaseURL 胶囊同一套尺寸。
   flex: 0 0 auto 让它不被压缩：被压的应该是渠道名。 */
.proxy-tag {
  flex: 0 0 auto;
  padding: 1px 8px;
  border-radius: var(--radius-control);
  border: 1px solid var(--color-border);
  background: color-mix(in oklab, var(--color-text-secondary) 10%, transparent);
  color: var(--color-text-secondary);
  font-size: var(--font-size-sm);
  font-weight: 500;
  line-height: 20px;
  white-space: nowrap;
}
/* 密钥数量/冷却胶囊：与代理胶囊同尺寸；冷却用 amber 提示加载时的状态
   （列表快照是加载时值，不是实时倒计时） */
.key-hint-tag { font-family: var(--font-family-mono); }
.key-hint-tag.is-cool {
  border-color: color-mix(in oklab, var(--color-orange) 35%, transparent);
  background: color-mix(in oklab, var(--color-orange) 15%, transparent);
  color: var(--text-amber);
}
/* 「模型」列：模型名与状态标记共处一格。用 flex 让名字先被压缩，
   标记（未定价 / 兜底）保持完整 —— 否则名字一长就把标记挤出 200px 的
   单元格，而单元格是 ellipsis 的，挤出去的部分直接看不见 */
.model-names {
  display: flex;
  align-items: center;
  color: var(--color-text);
  min-width: 0;
}
.model-names-text {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
}
/* 上游协议那一列：行内块自己截断（原因见模板里的注释） */
.proto-name {
  display: inline-block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: bottom;
}
/* 最近调用用等宽数字：这一列是时间量，比例字体下「分钟前」三个字的宽度
   会随数字变化，一列里参差不齐；tabular-nums 让它们对齐成一条竖线。
   这里原来还有一条 cursor: default，用来避免这一格出现文本 I 型；
   现在全站默认光标本身就是一张箭头图，继承下来就是箭头，不需要再声明。 */
.last-used {
  color: var(--color-text);
  font-variant-numeric: tabular-nums;
}
/* 「无记录」比正常时间弱一档：它是个空状态，不该和真时间抢同样的分量 */
.last-used.none { color: var(--color-text-secondary); }
/* 未定价提示：橙色而不是灰色 —— 它是一个待办，不是一句说明。
   文字色走 --text-amber 而不是 --color-orange：后者是「填充/图表」档，
   #f59e0b 压白底只有 2.15:1，12px 正文远达不到 AA 的 4.5:1
   （--text-amber 是同色相压深到 4.92:1 的那一档，见 theme.css 的语义色注释）。
   flex/nowrap 与 .fallback-hint 对齐：它是 flex 子项，不写就会被列宽压扁、
   把「2 个未定价」折成两行（2026-10-10 修，旧截图里能看到「2 个未 / 定价」）。 */
.unpriced-hint {
  flex: none;
  margin-left: 4px;
  padding: 0 5px;
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-orange) 15%, transparent);
  color: var(--text-amber);
  font-size: var(--font-size-sm);
  white-space: nowrap;
}
/* 兜底映射用主色而不是橙色：橙色是「这里缺东西」（未定价、探测失败），
   而兜底是用户主动配好的一项能力，不是待办。
   只写短名「兜底」，兜到哪个模型放 title —— 与「名称」列的代理胶囊同一处理 */
.fallback-hint {
  flex: none;
  margin-left: 4px;
  padding: 0 5px;
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-primary) 13%, transparent);
  color: var(--text-primary-ink);
  font-size: var(--font-size-sm);
  white-space: nowrap;
}
.muted { color: var(--color-text-secondary); }
/* 开关与异常图标同一行：图标紧跟在开关右侧，间距小一点才像「附属提示」 */
.enable-cell { display: inline-flex; align-items: center; gap: 6px; }
/* 异常提示用橙色，与「未定价」那类待办同色系；只在探测失败时出现 */
.health-warn { color: var(--text-amber); font-size: var(--font-size-md); }

/* 电磁断路器熔断微标（方案 1） */
.cooldown-tripper {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 1px 6px;
  border-radius: var(--radius-pill);
  background: color-mix(in oklab, var(--color-orange) 15%, transparent);
  border: 1px solid color-mix(in oklab, var(--color-orange) 35%, transparent);
  color: var(--text-amber);
  font-family: var(--font-family-mono);
  font-size: var(--font-size-2xs);
  line-height: 1.4;
  white-space: nowrap;
  animation: tripper-breathe 2s ease-in-out infinite;
}

@keyframes tripper-breathe {
  0%, 100% { opacity: 0.85; box-shadow: 0 0 4px color-mix(in oklab, var(--color-orange) 20%, transparent); }
  50% { opacity: 1; box-shadow: 0 0 8px color-mix(in oklab, var(--color-orange) 40%, transparent); }
}

.tripper-icon {
  font-size: var(--font-size-2xs);
}
/* 「顺序」表头在 44px 的列里折成了上下两行，把整行表头从 39px 顶到 61px：
   antd 在每侧留 8px 内边距，44px 的列只剩 28px 给文字，而这两个字正好是
   28px 宽，卡在折行的边界上。这里只收窄这一列的内边距，**不加列宽** ——
   列宽总和 1227 是量过的（见表格上方的注释），而且窄窗口下表格本来就在横向
   溢出、固定的「操作」列已经在挤左邻列，再加宽只会让那个问题更明显。
   选择器要一路写到 `> tr > th` 而不是只写 `.ant-table-thead th`：
   antd 自己的内边距规则带 4 个类（.ant-table-wrapper .ant-table
   .ant-table-small .ant-table-thead），写短了会被它压住、改了等于没改
   （实测：短选择器下内边距仍是 8px、表头仍是 61px） */
/* 批量处理进度：与提示条同高的小字，走 --color-text-secondary ——
   它是一个过程状态，不该抢走表格的注意力（role=status 让读屏也听得到） */
.batch-progress {
  color: var(--color-text-secondary);
  font-size: var(--font-size-sm);
}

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

/* RTT 徽章（方案 1） */
.rtt-badge {
  font-size: var(--font-size-2xs);
  font-family: var(--font-family-mono);
  padding: 0 5px;
  border-radius: var(--radius-pill);
  line-height: 18px;
  display: inline-block;
  white-space: nowrap;
}

.rtt-badge.is-fast {
  background: color-mix(in oklab, var(--color-green) 15%, transparent);
  color: var(--text-green);
  border: 1px solid color-mix(in oklab, var(--color-green) 30%, transparent);
}

.rtt-badge.is-mid {
  background: color-mix(in oklab, var(--color-blue) 15%, transparent);
  color: var(--text-blue);
  border: 1px solid color-mix(in oklab, var(--color-blue) 30%, transparent);
}

.rtt-badge.is-slow {
  background: color-mix(in oklab, var(--color-orange) 15%, transparent);
  color: var(--text-amber);
  border: 1px solid color-mix(in oklab, var(--color-orange) 30%, transparent);
}

.rtt-badge.is-fail {
  background: color-mix(in oklab, var(--color-red) 15%, transparent);
  color: var(--text-red);
  border: 1px solid color-mix(in oklab, var(--color-red) 30%, transparent);
}
</style>

<!-- 图标弹层 teleport 到 body，scoped 样式碰不到外层 popover 容器 -->
<style>
.channel-icon-popover {
  z-index: 2000;
}
.channel-icon-popover .ant-popover-inner {
  padding: 8px !important;
  border-radius: var(--radius-panel) !important;
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.22) !important;
  background: var(--color-fg) !important;
}
</style>

