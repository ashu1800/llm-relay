<script setup lang="ts">
// 请求日志面板 —— 2026-09-16 从 views/LogsView.vue 整块搬迁而来（该页面与数据看板合并）。
//
// 为什么是组件而不是继续当页面：并进看板之后外壳（内边距、工具栏、卡片排）留在
// 看板那边，这里只输出「表格 + 分页 + 详情抽屉」这一块。
//
// 列表**与卡片吃同一组筛选**（2026-10-26 站主要求，撤销 2026-09-16 的
// 「列表恒定全量」决定）：时间范围 / 密钥 / 渠道 / 模型四个条件由看板传进来，
// 与上面的概览卡说的是同一批请求 —— 「卡片筛了 A、列表显示 B」的两套口径
// 不再存在。另外仍能叠加约束的是两个排障深链：?trace_id=… 与 ?status_class=error，
// 它们由详情抽屉或外链带进来，是明确的排障动作。
// （契约脚本 check-contracts.mjs 里「列表不吃筛选」的旧断言已同步反转成
// 「必须吃筛选」，改这里时记得两边一起看。）
//
// 页面外壳（内边距、工具栏、卡片排、分页以上的留白）都在看板那边；
// 这里输出的是一个面板：表格 + 分页，外加详情抽屉。
//
// 面板标题栏与「导出」按钮已经去掉（2026-09-16）：标题「请求日志」只说了一遍
// 表头下面那排列名已经说清的事，却占掉 40px 高度 —— 去掉之后表体多出一整行；
// 导出按钮一并撤掉。接口 GET /api/admin/logs/export 仍保留（脚本
// scripts/test-log-filters.py 在用，也可直接 curl），但界面上已无入口——
// 看板工具栏那枚「导出 CSV」也于 2026-10-27 移除。
// 面板本身（背景 / 边框 / 圆角 / 内边距）
// 仍用 PanelCard，不传 title 时它不会渲染标题栏。
import { computed, nextTick, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { message } from '@/utils/feedback'
import { ArrowUpOutlined, CheckOutlined, CloseOutlined, CopyOutlined } from '@ant-design/icons-vue'
import { buildCurlCommand } from '@/utils/curl'
import { api } from '@/api/client'
import DataState from '@/components/DataState.vue'
import EmptyState from '@/components/EmptyState.vue'
import PanelCard from '@/components/PanelCard.vue'
import GroupTag from '@/components/GroupTag.vue'
import ChannelIcon from '@/components/ChannelIcon.vue'
import ClientIcon from '@/components/ClientIcon.vue'
// 显示解析层：用户映射（对照表）> 内置 CLIENT_META > 落库快照，
// 优先级收口在 clientDisplay.ts（与设置页的映射面板共用一份状态）
import { resolveClientIcon, resolveClientLabel, type ClientIconSpec } from '@/components/clientDisplay'
import { useClientAliases } from '@/composables/useClientAliases'
import { onLive, createThrottledLiveReloader, liveConnected } from '@/composables/useLive'
import { useCopyFeedback } from '@/composables/useCopyFeedback'
import NewLogEffect, { type FxTarget } from '@/components/NewLogEffect.vue'
import { useLogFxStore } from '@/stores/logFx'
import { splitCostParts } from '@/utils/money'
import { isUnpricedPricing, logCostText, pricingSourceText } from '@/components/logPricing'
import { writeClipboard } from '@/utils/clipboard'
import { fmtTime, fmtTimeCompact, pad2 } from '@/utils/fmtTime'
import { modalWidth } from '@/utils/modalWidth'
import { readStoredChoice, writeStoredChoice } from '@/utils/persistedChoice'
import { rafThrottle } from '@/utils/rafThrottle'
// 耗时家族（fmtMs / 档位 / 瀑布）与列宽纯逻辑（键 / 权重 / 摊法）已抽成独立模块：
// 三条分摊不变量与档位边界在 spec 里钉着，契约检查的阈值锚点也移了过去
import { fmtMs, latencyClass, latencyTicks, latencyTitle, latencyWaterfall } from '@/components/latency'
// 速度的口径抽成独立模块（2026-09-29）：它出过「几千 tok/s」的假值事故，
// 「一列一个口径」与四种量不到的情形在 speed.spec.ts 里逐条钉着
import { isOneShotStream, speedMissReason, speedOf, speedText } from '@/components/speed'
import {
  COL_KEYS,
  allocateWidths,
  clampColumnWidth,
  type ColKey
} from '@/components/logColumns'
import { autoHiddenColumns, visibleColumnKeys } from '@/components/logColumnAutoHide'
// 实时插行的处置判据（2026-10-11 抽出）：它有四种输入组合要测，
// 埋在 onLive 回调里测不到，而判错的表现是静默的 —— 见 logLive.ts 顶部
import { decideLiveInsert, pendingLogText } from '@/components/logLive'
import { logColumns, logDensity } from '@/components/logColumnVisibility'
import { protocolFlowView } from '@/components/protocolFlow'
import type { Channel, Paged, RequestLog } from '@/api/types'

const props = defineProps<{
  /** 从 URL 带进来的排障深链（?trace_id=… / ?status_class=error），可在工具栏上关掉。
   *  它们与下面四个筛选条件叠加生效。 */
  traceId: string
  statusClass: string
  /**
   * 从 URL 带进来的日志 id（?log=123，2026-10-11 加）：打开页面就直接展开
   * 那一条的详情抽屉。
   *
   * 为什么值得加：站内唯一的「把一条请求发给别人看」的方式原来是截屏或
   * 口述「第 3 行那个」。列表现在与卡片吃同一组筛选，「第 3 行」跟着视角走，
   * 换个时间打开同一条链接仍然是同一批记录。
   */
  logId?: number | null
  /**
   * 看板工具栏的四个筛选（2026-10-26 起由列表共同承担，撤销 2026-09-16
   * 的「列表恒定全量」决定 —— 契约脚本同步反转）。'all' 表示不筛选，
   * 与卡片同一套哨兵值。
   */
  range: string
  channelId: string
  model: string
  keyId: string
  /** 低频配置：渠道图标取自它，由看板取一次传下来 */
  channels: Channel[]
}>()

// 「只看这条链路」是详情抽屉里的入口，改的是看板持有的那个条件，所以只能往上抛。
// statusClass 2026-10-11 起也往上抛了：面板内新增了条件胶囊（就在排序说明那一行），
// 「仅失败」的清除入口因此回到面板里 —— 原来只能去屏幕另一端的看板工具栏关标签。
// logId 同理：抽屉开了哪一条属于「当前视角」的一部分，URL 由看板持有。
const emit = defineEmits<{
  (e: 'update:traceId', v: string): void
  (e: 'update:statusClass', v: string): void
  (e: 'update:logId', v: number | null): void
}>()

// 胶囊配色：分组已移除，模型与密钥的胶囊各自按**自己的名字**派色
//（utils/groupStyle 的名字派色回落路径）。一行内多枚胶囊颜色不同
// 曾被视为缺陷（那时要靠同色表达「同属一个分组」）；现在分组没了，
// 「同一来源同色」的约束也随之消失，名字派色反而让跨行扫读时
// 同一模型 / 同一把密钥的颜色保持稳定。

const loading = ref(false)
const rows = ref<RequestLog[]>([])
const total = ref(0)
const detailOpen = ref(false)
const current = ref<RequestLog | null>(null)
const currentProtocolFlow = computed(() => protocolFlowView(current.value || {}))

// ---- 列宽随内容自适应 ----
//
// 站主 2026-09-20 先要求「模型列按当前页最宽的内容调」，2026-09-23 推广到
// **每一列**：每列宽度由该列实际显示的内容决定，至少要把内容显示完整。
//
// 定宽的问题：原来那组常量是当初按「最坏情况」人工拍的（每个数的实测出处见
// 模板上方那段注释），数据一换长度就截断 —— 站里模型名都短（glm-5.3 一类）时
// 多出大半空白，换一批更长的渠道名/密钥名又重新出现截断。所以改成**量了再定**。
//
// 为什么「声明宽度 ≥ 内容所需宽度」就能保证内容完整：表格是
// table-layout: fixed，各列实际宽 = 声明宽 + 余量均摊份额（见 distribute），
// 只增不减；而容器比声明合计宽时余量按等额摊给各列、scroll.x 取摊后的合计
// （恰好等于容器宽）—— 各列渲染宽永远 ≥ 声明宽，内容就不会被 ellipsis 截断。
// 这正是本机制要保证的那条不变量。
//
// 量的对象有硬性要求：必须是**不被列宽压缩**的元素，scrollWidth 才等于
// 「装下全部内容需要的宽度」；对普通块级元素它等于 clientWidth，量不到内容。
// 又因为不能把内容块改成 inline-block / inline-flex —— ui-spec 第 10 条实测过，
// inline 级原子盒会把单元格行高从 41px 顶到 49px —— 块级 flex/grid 的列一律量
// **内部已 nowrap 的子元素**，再把固定前缀（图标、竖条、gap）加回去。
/**
 * 每列的 [下限, 上限]。
 *
 * 下限 =「再窄就放不下表头、或被压得不像话」的值，也就是原来那组定宽常量。
 * 上限是**软上限**：超出部分交给 ellipsis + 悬停 title。不设上限的话，一个
 * 60 字符的内部模型代号能把整行撑到看不见别的列，而那种值在真实数据里几乎
 * 不存在 —— 为它牺牲整张表的可读性不划算。
 */
const COL_BOUNDS: Record<ColKey, [number, number]> = {
  // 时间列现在按内容量（见 fmtTimeCompact 的说明：今天只显示时分秒）。
  // 下限 92 = 「昨天 23:59:59」这类最长形态在 12px 下的宽度 + 内边距，
  // 上限 170 留给跨年的完整日期
  time: [92, 170],
  model: [120, 300],
  // 思考（2026-10-27 从「思考强度」改名，同时去掉胶囊改为纯文字）。
  //
  // 两个变化各自的影响：
  //   表头 4 字 → 2 字：64px → 42px（两字 26 + 内边距 16）；
  //   内容去胶囊：原来要算「档位词 + 胶囊内边距 16 + 边框 2」，
  //               现在只要档位词本身。
  //
  // 实际宽 = 内容 + spec.pad(0) + CELL_PAD(16) + CELL_BREATH(6)
  //        （见 logColumns.clampColumnWidth —— 这两个常量容易漏算，
  //         第一版就是漏了 BREATH、又把文字宽估成 6.5px/字符，
  //         下限 62 比 medium 实际需要的 ~63px 还差 1px，
  //         表现为 "medium" 在格子里折成两行：mediu / m）
  //
  // 最长的两个档位词：medium 6 字符、minimal 7 字符。
  // 12px 正文字体下按 6.8px/字符（偏保守，含字距）估算：
  //   medium  ≈ 41 + 22 = 63px
  //   minimal ≈ 48 + 22 = 70px
  // 所以下限取 72（最长档位词 + 2px 余量），上限 84 给认不得的长档位词留点空间。
  // 内容仍是封闭集合（九个档位词 + 未知值原样展示），所以
  // DISTRIBUTE_WEIGHT 保持 0 —— 再宽只是空白。
  thinking: [72, 84],
  // 渠道列下限 130 → 128 → 88（2026-09-26）。
  //
  // 130 是 2026-09-16 那组人工定宽常量的遗留，当时按「最坏情况」拍。
  // 2026-09-23 改成按内容量之后它被原样留了下来，2026-09-24 降到 128 ——
  // 但那两次降法都是「按库里最长渠道名」定下限（CodingPlan，文字宽 82px），
  // 本质还是最坏情况常量，只是拍得小了点：渠道名是全表里最参差不齐的数据
  // （实测 GOAT 只要 37px、CodingPlan 要 82px），下限钉在任何一个大值上，
  // 碰上短名字的页面就是一列空白（站主 2026-09-26 截图反馈的正是这个）。
  //
  // 88 的来历：下限只负责两件事 —— 放得下表头（「渠道」二字 26px +
  // 单元格内边距 16 = 42px）与放得下「图标 + 短名字」的最小形态
  // （图标 18 + 间距 6 + 内边距 16 + 呼吸 6 + 4 字符 38px ≈ 84px）。
  // 「本页出现更长的名字时撑宽」交给测量（max(下限, 内容所需)），
  // 它对当前页的每一行都生效，不需要下限替它兜底。
  // 下限与测量用**同一套加法**（都含 CONTENT_MEASURE 的 pad：18 图标 + 6 间距），
  // 否则下限会稳定地比所需少一个 pad 的量（第一版算成 82 就漏了）。
  //
  // 这里踩过一次判据陷阱，记下来免得重蹈：`.chan-name` 有
  // `text-overflow: ellipsis`，被截断时 `scrollWidth` 会被压到接近
  // `clientWidth`（实测 clientW=74 / scrollW=75，而真实文字宽 82）——
  // 所以「scrollWidth ≤ clientWidth」对省略号列**不敏感**，
  // check-log-columns.mjs 原来那条在这列上会漏判；该脚本 2026-09-24
  // 补了「离屏 span 量文字宽」的判据来覆盖它。
  channel: [88, 240],
  tokens: [140, 200],
  elapsed: [120, 150],
  cost: [90, 140],
  speed: [118, 150],
  status: [64, 64], // 三位状态码 + a-tag，宽度固定
  key: [100, 200],
  // 客户端（2026-10-14 加）：图标 + 识别出的短名。下限 112 的构成与渠道列
  // 同一套加法 —— 表头「客户端」三字 36px + 内边距 16 = 52px 是硬下界；
  // 常见最长值 "Claude Code"（11 字符 ≈ 64px）+ 图标 18 + 间距 6 +
  // 内边距 16 + 呼吸 6 ≈ 110px —— 常见的客户端名都放得下。
  // 上限 220：已知最长显示名 "Anthropic TypeScript SDK" ≈ 150px + 图标与
  // 内边距 ≈ 200px，留一点余量；客户端名是我们可枚举的短串、长度有上界，
  // 不给模型列那一档（300）。识别不出的长 product token 超出部分交给
  // ellipsis + 悬停 title（少数情况，且悬停即可看全）。
  client: [112, 220]
}

/** 各列的「内容紧宽」：下限与当前页内容所需宽度取较大者，**不含**余量均摊。
 *  remeasureColumns 写入、distribute 读取。与 colW 分开存的原因：窗口 resize
 *  只需要按新容器宽重新均摊（内容紧宽不变），不必重新量内容 —— 两件事要能
 *  独立发生，均摊不能反过来要求一次测量。初值同 colW（首屏在测量落地前先
 *  按它们渲染）。 */
const baseW = reactive<Record<ColKey, number>>({
  time: 96,
  model: 190,
  thinking: 62,
  channel: 88,
  tokens: 150,
  elapsed: 120,
  cost: 90,
  speed: 118,
  status: 64,
  key: 100,
  client: 112
})

/** 运行时列宽（模板绑定值）= 内容紧宽 + 余量均摊份额，见 distribute。
 *  初值取原来那组定宽常量（模型列的 190 是它的常规值），
 *  首屏先按它们渲染、测量与均摊随后覆盖 —— 避免「先窄后宽」闪一下。 */
const colW = ref<Record<ColKey, number>>({ ...baseW })

// 列显隐（2026-10-10）：状态是单例，按钮在看板工具栏上
// （见 components/logColumnVisibility.ts 里「为什么不放在面板标题栏」）。
// 它影响三处：模板里各列的 v-if、列宽合计 scroll.x、以及余量分摊的对象。
//
// 这里**解构**成两个 ref 而不是留成 `logColumns.visible`：模板只会自动解包
// 顶层绑定，`logColumns.visible` 拿到的是 computed 本身（`.time` 恒为 undefined，
// 表现是所有列一起消失），解构之后模板里写 colShown.time 才是值。
const { visible: userColShown } = logColumns
const userHiddenKeys = computed(() => COL_KEYS.filter((k) => !userColShown.value[k]))

// 表格容器的可用宽度：响应式列显隐的输入。
//
// 为什么不用 window.innerWidth 或 vw：判的是「这条表体装不装得下」，
// 而表体宽 = 视口 − 侧栏 − 页面内边距（差 300~400px）。用视口宽会让
// 「侧栏展开 vs 收成图标栏」在同一视口宽度下表现出两种列显隐。
//
// 初值 0 表示**还没量到**：此时不自动隐藏任何列（见 autoHiddenColumns 对
// 0 的处理）—— 首帧闪一下「缺三列」再补回来比晚一点藏起来更难受。
const tableWidth = ref(0)

/** 宽度不足时自动隐藏的列（当前容器宽下） */
//
// 判据用 baseW（内容紧宽，**不含**均摊份额）而不是 colW：后者含余量分摊，
// 会随容器变宽而虚胖 —— 拿虚胖的宽度去判「装不装得下」，永远装不下。
//
// baseW 是 reactive 的：测量会就地更新它（见 remeasureColumns），
// 判据因此能在「内容变宽/变窄」后自动重算，不必靠 resize 事件顺带触发。
const autoHiddenKeys = computed(() => autoHiddenColumns(tableWidth.value, baseW))

/** 最终列显隐 = 用户手动隐藏 ∪ 宽度自动隐藏（任一隐藏即隐藏） */
const colShown = computed<Record<ColKey, boolean>>(() => {
  const out = {} as Record<ColKey, boolean>
  for (const k of COL_KEYS) {
    out[k] = userColShown.value[k] && !autoHiddenKeys.value.has(k)
  }
  return out
})

/** 当前可见列，顺序与 COL_KEYS 一致 —— 列宽合计与余量分摊都按它遍历 */
const colShownKeys = computed<ColKey[]>(() => visibleColumnKeys(colShown.value, COL_KEYS))

/**
 * 每列的内容锚点与固定前缀宽（px）。
 *
 * 没列出的（time / status / action）不参与测量：它们的内容宽度恒定，下限即
 * 所需宽度。pad 是内容之外必须一起算进去的部分：渠道的图标与间距、
 * 耗时的竖条与间距。
 *
 * 锚点的两条硬性要求：
 *  1. 选择器在表体里**只能匹配这一列**。测量是全局查询
 *     （`wrap.querySelectorAll('.ant-table-tbody ' + sel)`），跨列命中就会把
 *     别的列的内容算进本列。
 *  2. 元素要「不被压缩」：块级 flex/grid 量的是自己的盒子，行内级（inline-flex /
 *     inline-block）才是紧贴内容的 shrink-to-fit。
 *
 * 第 1 条是 2026-09-23 的实测教训：密钥列原来写的是 '.group-tag'，而模型名与
 * 密钥名都用 GroupTag 渲染 —— 模型列那枚更宽的胶囊（deepseek-v4.1-flash ≈ 123px）
 * 也被算了进来，密钥列因此常年 145px，而那一页的内容只需要 71px（多出 58px 空白）。
 * 现在密钥列用只属于它的 .key-tag（配 .gt-text 内层锚点）。
 *
 * 第 2 条的坑比字面更深（2026-09-26 长内容实测补）：「不被压缩」不只是
 * display 类别的事 —— 看着安全的盒子也可能被列宽压扁：
 *   · flex 子项（min-width: 0 + overflow: hidden，如 .chan-name）；
 *   · 带 max-width: 100% 的 inline-block（如 GroupTag 的 .key-tag）。
 * 压扁后 rect = 当前可用宽，测量变成「量列宽自己」：长内容时每轮只比
 * 上一轮多 6px（(col−40)+46 = col+6），而测量只在行变化时跑 ——
 * 静态加载下永远爬不到真实宽度，长名字一直挂着省略号。
 * 解法是把锚点挪到**内层 inline 盒**（.chan-text / .gt-text）：
 * inline 盒放不下就溢出、任何容器都压不扁它，rect 恒等于文字真实宽度；
 * 省略号仍由外层的 overflow + text-overflow 负责画，视觉不变。
 */
const CONTENT_MEASURE: Partial<Record<ColKey, { sel: string; pad: number }>> = {
  model: { sel: '.model-cell', pad: 0 }, // inline-flex + nowrap，放不下就溢出、不被压缩
  // 思考：去掉胶囊后内容是普通 inline 文字（2026-10-27），直接给它一个
  // 类名来量 —— 不再有「外层 flex 把内层压扁」那个坑（.think-pill 当初
  // 就是因为是 inline-flex 被单元格内容宽约束，才只能量内层 .think-text）。
  // pad 0：没有胶囊内边距与边框了，单元格内边距由 CELL_PAD 统一加。
  thinking: { sel: '.think-level', pad: 0 },
  // 渠道：量的是**内层 .chan-text**（inline 盒，放不下就溢出），不是 .chan-name。
  // .chan-name 是 flex 子项（min-width: 0）会被列宽压扁：压扁后 rect = 可用宽，
  // 量它等于量「当前列宽装了多少」—— 长名字时每次测量只比上一次多 6px
  // （(col−40)+46 = col+6），静态加载下永远爬不到内容真实需要的宽度，
  // 表现就是长渠道名一直挂着省略号（2026-09-26 长内容实测抓到）。
  // inline 盒不会被压缩（放不下就溢出），rect 恒等于文字真实宽度。
  // pad 24 = 18 图标 + 6 间距，与 .chan-cell 的一套加法一致
  channel: { sel: '.chan-text', pad: 24 },
  // 词元的锚点是整格（两排共用一个网格，量它就是量最宽的那一排）。
  // 2026-09-24 之前锚点是 .tk-line，那时它是 display:flex 的定宽轨道 ——
  // 量到的是轨道（恒 128px）而不是内容，列宽因此锁死在初值；
  // 现在 .tk-line 是 display:contents（只为一排共用轨道），
  // 根本量不到盒子，必须换成 .token-cell（width: fit-content，紧贴内容）
  tokens: { sel: '.token-cell', pad: 0 },
  elapsed: { sel: '.dur-line', pad: 9 }, // 3 竖条 + 6 间距
  cost: { sel: '.txt-cell', pad: 0 },
  speed: { sel: '.spd-cell', pad: 0 }, // inline-flex + nowrap
  // 密钥：量 .key-tag 里由 GroupTag 渲染的内层 .gt-text（inline 盒）。
  // .key-tag 自己是 inline-block 但带 max-width: 100% —— 会被单元格内容宽
  // 压扁（与 .chan-name 同一个坑：量到的是「当前列宽」，长密钥名撑不开列）。
  // pad 18 = 胶囊自己的左右内边距 16 + 边框 2（以前量整个胶囊、pad 记 0，
  // 那份加法随锚点一起搬进来）
  key: { sel: '.key-tag .gt-text', pad: 18 },
  // 客户端：量 .cli-text（普通 inline 盒，放不下就溢出、不被列宽压扁，
  // 与 .chan-text 同一个理由）。pad 24 = 18 图标 + 6 间距，与 .cli-cell
  // 的一套加法一致 —— 下限与测量必须用同一套加法，否则下限会稳定地比
  // 所需少一个 pad（渠道列第一版算成 82 就漏了 6px 间距，这条坑记在
  // channel 那一栏的注释里）。
  client: { sel: '.cli-text', pad: 24 }
}

/** 各列宽之和。模板里每列的 :width 与表格 scroll.x 都取这里 ——
 *  宽度只有这一份定义。此前模板写一遍、求和再抄一遍，漏改的表现是表格出现
 *  非预期的横向滚动，而且看不出是哪一列错。
 *  列宽含余量均摊份额（见 distribute）：宽窗口下合计恰好等于容器可用宽，
 *  scroll.x 作为 min-width 不再与容器打架；窄窗口下合计即声明宽，
 *  横向滚动的边界与声明一致。 */
const columnsTotal = computed(() =>
  colShownKeys.value.reduce((sum, k) => sum + colW.value[k], 0)
)

/** 弹性列（模板里那列不绑 width 的空列）的单元格属性：内联清零内边距 ——
 *  antd 的 th/td 自带 8px 左右内边距，不清零的话，横向滚动时收到 0 宽的
 *  它仍会占 16px、留一道空缝。走内联 style 而不是 class + 样式规则：
 *  内联不参与选择器级联，天然压过 antd 运行时注入的 CSS-in-JS padding，
 *  无需 !important（antd 表格样式里 padding 均无 !important，已核）。 */
const elasticCell = () => ({ style: { padding: 0 } })

/**
 * 把容器比「内容紧宽合计」宽出来的余量**摊**进列里。
 *
 * 历史（2026-09-26，两刀）：
 *   上午：弹性列（不绑 width 的那列）独吞余量 → 1920 视口下 582px 全堆一处，
 *   密钥与操作之间空出一整条（站主当日截图反馈）。
 *   下午：改为**等额**摊给每一列（leftover/10），空白均匀、无集中空洞 ——
 *   参考站的同款日志表正是整表均匀留白的形态（.shots/light-logs.png）。
 *
 * 2026-09-27 起再改为**加权**等价形态（权重表见 logColumns.ts）：等额解决了
 * 「集中空洞」，但对固定窄列是浪费 —— status/action 的内容是一枚胶囊、
 * 一个图标按钮，拉宽只产生空白；真正会 ellipsis 截断的 model/channel/key
 * 才是余量的去向。加权后空白仍然分散在各列（不会回到集中空洞），
 * 只是长文本列多拿、固定列不拿。
 *
 * 摊法本体是 logColumns.allocateWidths（纯函数，三条不变量在 spec 里钉着）；
 * 这一层只做 DOM 读数（容器可用宽）与响应式写入。分摊后各列实际宽 =
 * 声明宽 + 份额，仍满足「声明 ≥ 内容所需」的不变量（只增不减），内容不会被
 * 截断；Σ份额 = leftover，scroll.x 取新的合计恰好等于容器宽，表格不再有
 * 横向滚动，弹性列只剩浮点零头（亚像素）可吸收 —— 它仍留着，窄窗口
 * （内容比容器宽）时它收 0、不留缝的职责不变。
 *
 * 返回是否有列宽被写掉：调用方据此决定要不要在重渲染后重新量位置
 * （亮带、滚动提示）。均摊的写入要经 Vue 重渲染才落到 DOM —— 同一帧里
 * 再去读表格的滚动状态，读到的还是旧列宽。
 */
function distribute(): boolean {
  const body = tableWrap.value?.querySelector<HTMLElement>('.ant-table-body')
  if (!body) return false
  // clientWidth 已扣除纵向滚动条：表体有滚动条时容器 1694、可用 1686，
  // 余量必须按 1686 摊，否则合计超宽、表格出现 1~8px 的假横向滚动
  const avail = body.clientWidth
  if (!avail) return false
  // 只按**可见列**分摊：关掉的列不渲染，也就不该分走余量
  // （allocateWidths 的 keys 参数，不变量在可见子集上仍然成立）
  const want = allocateWidths(avail, baseW, colShownKeys.value)
  let changed = false
  for (const key of COL_KEYS) {
    // 同值不写：resize 事件连发时每帧都进来，写同样的值不该触发整表重渲染
    // （同一容器宽下算出的值逐位相同，比较是安全的）
    if (colW.value[key] !== want[key]) {
      colW.value[key] = want[key]
      changed = true
    }
  }
  return changed
}

/**
 * 各列当前量到的**内容宽**（不含内边距），按列存。
 *
 * 为什么要留这一份：实时插行只量新插入的那几行，而列宽必须容纳**整页**最宽
 * 的那条内容 —— 只看新行的话，一条窄内容会让列宽缩回去（`changed` 判断会写回
 * 一个更小的值），整页跟着重排一次，观感是「列宽自己跳了一下」。
 * 全量测量时重置它（那一页的行集合整个换了，旧行不该再影响宽度）。
 */
let measuredW: Partial<Record<ColKey, number>> = {}

/**
 * 按当前页内容重算各列宽度。
 *
 * @param rowEls 只量这几行（实时插行的增量路径）；不传 = 量整页（翻页 / 换筛选 /
 *   首屏 / 列显隐变化）。传了它就不再重置 measuredW —— 增量与累计要相加。
 *
 * 一次把所有锚点读完再统一写回：读一次写一次会让浏览器反复重排 ——
 * 100 行 × 7 列这个量级下，两种写法的差别是肉眼可见的卡顿。
 */
function remeasureColumns(rowEls?: HTMLElement[]) {
  const wrap = tableWrap.value
  if (!wrap) return
  // 空表不量：加载中 / 筛选无结果时量不到内容，会把列宽收到下限白闪一下
  if (!wrap.querySelector('.ant-table-tbody tr[data-row-key]')) return

  const incremental = !!rowEls
  // 全量测量：这一页的行集合换了，旧的累计值作废
  if (!incremental) measuredW = {}
  // 增量测量只在这些行里查锚点；全量测量在整张表里查。
  // 两者选择器必须不同：增量时 root 是 <tr>，`tr.querySelectorAll('.ant-table-tbody X')`
  // 会在这一行**内部**找一个 tbody 后代，永远查不到。
  const roots: HTMLElement[] = rowEls ?? [wrap]
  const sel = (spec: { sel: string }) => (incremental ? spec.sel : `.ant-table-tbody ${spec.sel}`)

  const next: Partial<Record<ColKey, number>> = {}
  for (const key of COL_KEYS) {
    // 关掉的列不在 DOM 里，量它只会得到 0（然后被 max===0 分支静默跳过，
    // 看起来「没事」）；显式跳过，读起来才知道这里是有意为之
    if (!colShown.value[key]) continue
    const spec = CONTENT_MEASURE[key]
    if (!spec) continue
    let max = 0
    for (const root of roots) {
      root.querySelectorAll<HTMLElement>(sel(spec)).forEach((el) => {
        // getBoundingClientRect 而不是 scrollWidth。两者对**块级/行内块**锚点
        // 是同一个数（实测 .model-cell 172.2 对 172、.key-tag 72.8 对 71，
        // 差的是亚像素舍入），但对 **display: inline** 的锚点只有前者有效：
        // inline 元素不生成盒子，scrollWidth / clientWidth 恒为 0。
        //
        // 费用列的锚点 .txt-cell 必须是 inline（inline-block 会参与行盒、
        // 把单元格行高从 44px 顶到 49px，见那里的注释），于是 2026-09-24
        // 之前的 `const w = el.scrollWidth` 在这列上永远读到 0，
        // 走进下面的 `max === 0 → continue` 分支 —— 费用列因此**从未**随内容
        // 变过宽，一直停在初值 90px。这是本次 UI 审评实测发现的：
        // 该列金额最长 72.3px，加内边距与呼吸位需要 94px，90px 是差一点的，
        // 而列宽自适应看起来「生效了」，所以一直没被发现。
        //
        // 亚像素：rect.width 带小数（72.3），取整后再进下面的 ≥2px 抖动判断
        const w = Math.ceil(el.getBoundingClientRect().width)
        if (w > max) max = w
      })
    }
    if (max === 0) continue // 本页该列没有锚点（如全是空值），保持原宽
    // 增量：与已累计的内容宽取大者；全量：这一列就是本次量到的值
    const acc = incremental ? Math.max(measuredW[key] ?? 0, max) : max
    measuredW[key] = acc
    const [lo, hi] = COL_BOUNDS[key]
    next[key] = clampColumnWidth(acc, spec.pad, lo, hi)
  }

  let changed = false
  for (const key of COL_KEYS) {
    const want = next[key]
    if (want === undefined) continue
    // 只在 ≥2px 时写：1px 的抖动不值得让整张表重排一次
    // （列宽一抖，所有行的扫光位置都要跟着重算）
    if (Math.abs(want - baseW[key]) >= 2) {
      baseW[key] = want
      changed = true
    }
  }
  // 首次测量可能没越过 2px 阈值（内容与初值几乎一致），但余量还没摊过 ——
  // 均摊必须无条件跑，不能只在 changed 时跑。它自己也可能写列宽
  // （如行数增减让纵向滚动条出现/消失、容器可用宽变了），所以返回值
  // 要与 changed 合起来看：任何一个动了列宽，亮带与滚动提示都得重量
  const spread = distribute()
  // 列宽变了 → 行宽也变了 → 正在飞的扫光亮带要重新定位
  // （nextTick：均摊经 Vue 重渲染才落到 DOM，提前量到的是旧列宽）
  if (changed || spread) {
    nextTick(repositionBeams)
    // 列宽一变，「右边还有没有内容」也跟着变（列变窄可能就不再需要滚动）
    nextTick(syncScrollHints)
  }
}

// 列宽在 rows 变化后重算：翻页 / 换筛选 / 首屏的整批替换，以及实时推送插行
// （后者也走这里，阈值负责把抖动挡在外面）。
//
// 排进 rAF 而不是直接 nextTick（2026-09-27 性能收口）：直播高峰一秒能推
// 多批，每批都整表量一遍几何（getBoundingClientRect × 列数 × 行数）会让
// 主线程一直在强制布局。Vue 的 flush 是微任务、一帧内可能连着好几轮，
// rAF 把同一帧里的多轮触发合并成帧首一次 —— 代价是测量晚半帧（推送行
// 先渲染、下一帧才定列宽），对 2px 阈值的自适应列宽完全无感。
const remeasureRaf = rafThrottle(remeasureColumns)
watch(rows, () => remeasureRaf())
// 列显隐变化后同样要重量：可见列的集合变了 → 分摊对象与 scroll.x 都变了。
// （distribute 走的是同一套读数，所以复用同一个 rAF 节流入口即可）
watch(colShownKeys, () => remeasureRaf())

// ---- 新日志的扫光（那条彩虹只为「刚插进来的行」而闪）----
//
// 存的是「正在做入场动画的行 id」，命中就给这一行加 is-new（一个纯标记的类，
// 不带任何样式，见文件末尾为什么不能给它挂样式）。
// 用 Set 而不是给行数据加字段：行数据来自接口，往里塞 UI 字段会跟着进详情抽屉、
// 进导出、进任何复制它的地方；id 集合只活在这一次动画里。
const freshIds = ref(new Set<number>())

// 2s 动画 + 0.4s 余量。到点把 id 与那条亮带一起撤掉。
const FRESH_MS = 2400
// 只留「还没到期的计时器」：到点后从集合里自摘。面板是常驻组件，
// 每条新日志都会 markFresh 一次，数组只增不减的话一个月能攒上万个
// 死 id（无害但不体面）。
const freshTimers = new Set<number>()

/**
 * 正在做入场动画的那些行的位置（三档动效共用这一份）。
 *
 * 为什么是「独立的一层」而不是画在 tr 的 ::after 上（第一版就是那么写的，
 * 在 1440 视口下一切正常，直到有人在更宽的窗口里看见右侧空出一片）：
 * tr 里一旦出现非单元格子元素（::after 就是一个），Chrome 在
 * `table-layout: fixed` 下就不再把它多出来的宽度分给各列 —— 整张表会从
 * 「铺满容器」的宽度塌回声明宽度（实测 1600 视口：每格 200/200/167/… →
 * 155/155/130/…，行右边界 1575 → 1277），而表头是另一张表、照旧铺满，
 * 于是右边空出一条，直到动画结束才恢复。隔离验证过：去掉伪元素、只留
 * position: relative，列宽全程正常；只把 position 改成 static、留着伪元素，
 * 照样塌 —— 起因就是那个伪元素。挂到单元格上也不行：固定列是 sticky，
 * 它里面的绝对定位伪元素会被放到行外（实测盒子 x 148→1482，而行是 241→1575）。
 *
 * 所以改成在表格外面套一层自己控制的容器，量出新行的位置再交给
 * components/NewLogEffect.vue 去画：表格内部 DOM 一个字节都不动，
 * 列宽、固定列、滚动都不受影响。
 */
const fxTargets = ref<FxTarget[]>([])
const tableWrap = ref<HTMLElement | null>(null)

/** 亮带厚度：分割线是单元格的 1px 下边框（separate 布局下算在行高内），盖住它再往上压 2px */
const BEAM_H = 3

/** 按 id 找回那一行，重新量位置。滚动或改窗口大小后要再调一次 */
function repositionBeams() {
  const wrap = tableWrap.value
  if (!wrap) return
  const base = wrap.getBoundingClientRect()
  fxTargets.value = fxTargets.value.map((b) => {
    const tr = wrap.querySelector(`tr[data-row-key="${b.key}"]`)
    if (!tr) return b
    const r = tr.getBoundingClientRect()
    return { ...b, top: r.bottom - base.top - BEAM_H, left: r.left - base.left, width: r.width }
  })
}

// 亮带飞行的那 2 秒里，用户可能滚动列表（新行被顶上去）或改窗口大小：
// 位置得跟着重算，否则亮带会停在旧位置 —— 扫光只有两秒，但「停错地方」比不闪更糟。
// scroll 用 capture：滚动事件不冒泡，而真正滚的是表格内部的 .ant-table-body。
// 挂的是 rAF 节流版：滚轮连发的事件合并到每帧一次定位。
let beamWatchAttached = false
const repositionBeamsRaf = rafThrottle(repositionBeams)
function attachBeamWatch() {
  if (beamWatchAttached) return
  beamWatchAttached = true
  window.addEventListener('scroll', repositionBeamsRaf, true)
  window.addEventListener('resize', repositionBeamsRaf)
}
function detachBeamWatch() {
  if (!beamWatchAttached) return
  beamWatchAttached = false
  window.removeEventListener('scroll', repositionBeamsRaf, true)
  window.removeEventListener('resize', repositionBeamsRaf)
  repositionBeamsRaf.cancel()
}
watch(
  fxTargets,
  (v) => {
    if (v.length) attachBeamWatch()
    else detachBeamWatch()
  },
  { deep: true },
)

// ---- 固定列的边界提示：只在真的藏了内容时才画 ----
//
// 两枚固定列（左侧「请求时间」、右侧「操作」）都盖在别的列上面。
// 横向滚动时被盖住的可能正好是数字 —— 1055 视口下「词元」列只剩
// `↓ 2.38K` 和 `22K 99.59%`（真实是 `↑ 131.22K ↓ 2.38K`），
// 用户读到的是一个看起来小一个数量级的残缺值，而屏幕上没有任何提示。
//
// 为什么不用 antd 自带的固定列阴影：它有这套机制（`.ant-table-ping-left/right`
// 挂在表根上，`.ant-table-cell-fix-left-last::after` 上加 inset box-shadow），
// 但**实测在这张表上不工作** —— 1055 视口滚到中段、末尾，表根的类名里
// 始终只有 `ping-right`、`::after` 的 boxShadow 恒为 `none`。
// 所以这里自己画一条渐隐，并且**自己判断什么时候该显示**。
//
// 判断依据不是「能不能滚」（那会让 1440 这种本来就不滚的宽度上也常亮一条
// 无意义的阴影 —— 本文件第一版就是这么错的），而是分别看两侧：
//   canLeft  = 已经向右滚了（左边有内容被盖住）
//   canRight = 还没滚到底（右边还有内容）
// 两侧各自独立，滚到最左时左侧不画、滚到最右时右侧不画。
const canScrollLeft = ref(false)
const canScrollRight = ref(false)

function syncScrollHints() {
  const body = tableWrap.value?.querySelector<HTMLElement>('.ant-table-body')
  if (!body) {
    canScrollLeft.value = false
    canScrollRight.value = false
    return
  }
  // 1px 容差：缩放比例非整数时 scrollLeft 会有零点几像素的余量，
  // 严格比较会让「已经滚到底」被判成「还能再滚」，右侧阴影因此不消失
  canScrollLeft.value = body.scrollLeft > 1
  canScrollRight.value = body.scrollLeft < body.scrollWidth - body.clientWidth - 1
}

// 滚动提示的 rAF 节流版（节流器的说明见 remeasureColumns 下方的 rafThrottle）：
// 挂到 scroll 捕获监听上，滚轮连发的事件合并成每帧判一次两侧有没有被盖住。
const syncScrollHintsRaf = rafThrottle(syncScrollHints)

// ---- 新日志入场动效：档位来自系统设置，立刻生效（store 是同一个实例）----
//
// 三档的机制与各自踩过的坑都写在 components/NewLogEffect.vue 里，这里只管一件事：
// 把量好的行位置传下去。
//
// 动效档位变了不需要重取数据，也不需要重挂表格：换的只是特效层怎么画（靠
// .log-table 上的 data-fx，见模板）。飞行中的位置数据不清 —— 切档时那条亮带/光晕
// 会按新档的样式接着画完，这比"切一下就全没了"更自然。
const logFx = useLogFxStore()

/**
 * 标记这些行「刚新增」，让它们做一次入场动画。
 *
 * 只有实时推送触发的两种更新会调它（见 onLive 与 load 的 silent 分支）：
 * 筛选变化、翻页、点刷新、重试都是用户主动重取，整屏都在换，闪一排彩虹没有信息量；
 * 而「凭空多出来一行」才需要提示，否则用户根本不会注意到列表变了。
 *
 * loadedOnce 是一道必须在的闸：首屏那次列表请求还没回来时，实时推送可能先到了，
 * 那一帧里的行会「先被当成新增」（此时 rows 还是空的，无从比对），接着首屏响应
 * 又把这些行整批画出来 —— 结果是刚打开/刚刷新页面就扫一次。实测在刷新页面的
 * 4.5 秒窗口里抓到了这一下：那期间恰好有一条真实请求入库。语义上也说得通
 * （它确实是新日志），但表现为「刷新就闪」，与「只有新来的才闪」这条约定不符，
 * 所以首屏落地之前一律不标。
 */
let loadedOnce = false

function markFresh(ids: number[]) {
  if (!loadedOnce) return
  const fresh = ids.filter((id) => !freshIds.value.has(id))
  if (!fresh.length) return
  for (const id of fresh) freshIds.value.add(id)
  // 效果层要等这一行渲染出来才量得到位置（扫光的亮带与光晕的光带用的是
  // 同一次测量结果）
  nextTick(() => {
    const wrap = tableWrap.value
    if (!wrap) return
    const base = wrap.getBoundingClientRect()
    for (const id of fresh) {
      const tr = wrap.querySelector(`tr[data-row-key="${id}"]`)
      if (!tr) continue
      const r = tr.getBoundingClientRect()
      fxTargets.value.push({ key: id, top: r.bottom - base.top - BEAM_H, left: r.left - base.left, width: r.width })
    }
    // 新行插入会把所有正在飞行中的老行整体顶下去（两次日志间隔 1 秒左右时
    // 必现）：老亮带没有跟着行走，就留在旧行的位置上 —— 正好是第二条新行
    // 的位置，与第二条的亮带叠在一起，看起来就是「两次动画播在了同一行」。
    // 按行 key 把全部飞行中的 target 重新量一遍，各归各行。
    // （repositionBeams 原本只挂在 scroll/resize 上，行数变化不触发它 ——
    //   这正是这条 bug 只在连发时出现的原因。）
    repositionBeams()
  })
  const timer = window.setTimeout(() => {
    freshTimers.delete(timer)
    const gone = new Set(fresh)
    for (const id of fresh) freshIds.value.delete(id)
    fxTargets.value = fxTargets.value.filter((b) => !gone.has(b.key))
  }, FRESH_MS)
  freshTimers.add(timer)
}

// ---- 「思考」列：入站思考参数的归一档位 → 色点颜色 ----
//
// 档位由后端 relay.ExtractThinkingLevel 归一（openai 的 reasoning_effort、
// GLM 的 thinking.type、anthropic 的 budget_tokens 粗分档、gemini 的
// thinkingConfig，四家归到同一套词表）。展示**不翻译**（站主要求统一英文）：
// 档位词本身就是各家协议词汇，翻译成中文反而和导出 CSV、详情抽屉对不上。
// 空 = 请求没带思考参数 —— 它不是「off」：一个是「没说」，一个是
// 「说了不要」，必须可区分。认不得的档位原样展示：诚实优于猜测。
//
// 胶囊形态与模型/密钥的 GroupTag 同款（描边胶囊、无动效 —— 2026-09-18
// 站主点名撤掉之前的整套分层动效），档位之间只靠颜色区分：
//   off/minimal 灰（关掉的、没说的）  low 青   medium 琥珀   high 品红
//   on 绿   auto 蓝   xhigh 暗琥珀   max 血红（effort 的最高档）
// 文字色的对比度处理（淡底上原色多数不达 4.5:1）在 .think-pill 的 CSS 里
// 做 oklab 混黑/混白，这里只管「哪个档位是哪个颜色」。
const THINKING_COLORS: Record<string, string> = {
  off: '#8c8c8c',
  minimal: '#bfbfbf',
  low: '#36cfc9',
  medium: '#faad14',
  high: '#eb2f96',
  on: '#52c41a',
  auto: '#1677ff',
  // xhigh / max 是 anthropic 4.6+ output_config.effort 的两档
  // （Claude Code 发的就是 max）。max 曾经只由客户端自定义档位用上。
  xhigh: '#d48806',
  // max 2026-09-23 由琥珀改成血红（站主要求）：它原本与 medium 同为 #faad14，
  // 两枚胶囊在列表里根本分不出来，而它恰恰是最高档、最该一眼认出的那个。
  // 取纯红 #a10000 而不是更暗的 #8b0000（darkred）：这一族的颜色还要当 13% 的
  // 淡底与 32% 的描边用，太暗的基色做出来的底发灰、看不出红调。
  // 与项目里另外两个红也拉得开 —— --color-red #ea4343、--text-red #c0392b
  // 都是偏砖的珊瑚红，这个是纯红；与 high 的品红 #eb2f96 差在色相上。
  max: '#a10000',
}

function thinkingColor(level?: string) {
  if (!level) return ''
  return THINKING_COLORS[level] ?? '#8c8c8c'
}

/**
 * 思考胶囊的悬停说明（2026-10-11 补）。
 *
 * 胶囊上只有档位原文（off / minimal / low / medium / high / on / auto，
 * 新版 Anthropic 还有 xhigh / max），而全表没有一处解释它是什么、从哪来的 ——
 * 站主对这个胶囊的疑问正是「这个 low 是我设的还是上游返回的」。
 *
 * 准确的答案：**来自入站请求体**，由后端按协议归一化
 * （OpenAI 的 reasoning_effort、Responses 的 reasoning.effort、
 * Anthropic 的 output_config.effort 与旧版的 thinking.budget_tokens，
 * 见 backend/internal/relay/thinking.go）。它记录的是「客户端要求什么强度」，
 * 不是「上游实际思考了多少」—— 上游把预算用满还是用一半，这一格看不出来。
 *
 * 空档不渲染胶囊（没带思考参数 ≠ off），所以这里不需要处理空值。
 */
function thinkingTitle(level: string) {
  return (
    level +
    '：客户端在这次请求里要求的思考强度（后端按协议归一化后的值）。' +
    '它来自请求体而不是上游的返回 —— 上游实际思考了多少，这一格看不出来。'
  )
}

// 兜底胶囊的颜色。用紫色：它不在思考档位的九色里（那九色各自已有明确语义），
// 也不与「未定价」的橙色系撞车 —— 橙色在全站的含义是「这里缺东西、待处理」，
// 而兜底是用户主动配好的一项能力，不是待办。
// 与 .think-pill 共用胶囊形态，于是「模型列里第三个小胶囊」在扫列表时
// 能被认出是同一类状态标记，而不是模型名的一部分。
const FALLBACK_COLOR = '#722ed1'

/** 行的 class 由「是否刚新增」与「键盘穿梭活动行」决定；antd 在它自己的渲染里调用它 */
function rowClassName(record: RequestLog, index: number) {
  const isNew = freshIds.value.has(record.id)
  const isActive = activeRowIndex.value === index
  if (isNew && isActive) return 'is-new is-active-row'
  if (isNew) return 'is-new'
  if (isActive) return 'is-active-row'
  return ''
}

// 分页是本面板自己的状态：翻页不该惊动看板上方那些卡片
// （改深链条件要回第一页，见 search）
const page = ref(1)
// 每页条数默认 20，且记住用户的选择 —— 一页看 20 条还是 100 条是阅读
// 习惯，每次刷新都回 20 是重复劳动。读的时候只认下面的合法选项，
// 旧值/脏数据一律回落到默认（容错说明见 persistedChoice）。
const PAGE_SIZE_KEY = 'log-page-size'
const PAGE_SIZE_OPTIONS = ['20', '50', '100']
const pageSize = ref(Number(readStoredChoice(PAGE_SIZE_KEY, PAGE_SIZE_OPTIONS, '20')))

// 排序已移除（站主 2026-10-27）：列表固定「最新在前」，即 id DESC。

// ---- 第 1 页之外攒下的新日志（2026-10-11）----
//
// 新日志按定义属于第 1 页，所以用户翻到第 3 页看历史时，推送来的行既不该插进来
// （会让这一页错位），也没必要为它重取（用户看的不是最新）。但「刚才又来了 N 条」
// 这件事要让他知道 —— 否则「翻页之后列表就冻住了」和「真的没有新请求」长得一模一样。
// 处置判据在 components/logLive.ts（有单测）；这里只负责累计与提示。
// 回到第 1 页（点提示条或点分页器）即清零。
const pendingNew = ref(0)
const pendingText = computed(() => pendingLogText(pendingNew.value, page.value === 1))

// 表体的高度上限，交给 antd 的 scroll.y。
//
// 它现在只剩一个作用：**让 antd 渲染出「表头 / 表体」分离的固定表头结构**
// （有没有 scroll.y 决定它走哪套布局），同时作为表体的 max-height。
//
// 高度本身不再在这里算。原来是 `calc(100vh - 286px)` —— 把工具栏 50、卡片排 83、
// 表头 39、分页 56、各处内外边距逐项加起来，再从视口里减掉：205 + 81 = 286。
// 这笔账记了六七项，其中卡片排的高度还会随文案换行在 83~98 之间变（实测），
// 于是常量与现实差一点，面板底边就差一点。站主 2026-09-17 反馈的
// 「主页左侧栏与右侧容器底部不在一条水平线上」，实测正是面板底边比左侧栏高 7.6px
// （那 8px 是面板自己的下外边距，它被算进了预算里、却又落在面板底边之下）。
//
// 现在改由弹性分配决定：内容区 → 看板 → 这块面板 → antd 那几层 div → 表体，
// 表体拿到的就是「面板里除表头与分页之外剩下的高度」（见样式里那一段）。
// 与逐项相减相比，它不依赖任何一项的具体高度：卡片换行变高、工具栏多一句提示、
// 顶上多出一条默认密钥告警，表体都自己让位。
//
// 传 100% 而不是某个像素：作为 max-height 它相对表格容器算，容器高度确定时
// 不会成为新的限制（实测各视口下表体都是「填满」，没有一处被它截断）；
// 万一弹性链断了，它退化成「按内容全长」—— 50 行 2062px，整页立刻出现大滚动条，
// 一眼就能看出来。这比一个悄悄差 8px、要拿尺子量才发现的魔法数字好。
//
// 为什么仍然锁死而不是让它按内容长：一页几十行（20/50/100 可选）、每行约 40px，
// 放开就是上千像素，筛选栏与分页要滚很久才够得着；参考站也是这个做法
// （实测 .ant-table-fixed-header，表体内部滚动、表头固定）。
// 不锁的话整个文档都在滚，左侧菜单还会被一起带走。
const TABLE_BODY_Y = '100%'

// 日志本身只存了渠道名与渠道 id，图标得回渠道表里取。
// 取不到（渠道事后被删）时 ChannelIcon 会退回「首字母 + 按名字派生的底色」——
// 与渠道页、渠道下拉是同一套规则，同一条渠道在哪儿看都长一样。
function channelIconOf(id: number) {
  return props.channels.find((c) => c.id === id)?.icon ?? ''
}

// buildParams 拼列表的查询串。
//
// 2026-10-26 起列表与卡片吃**同一组**条件（站主要求列表纳入筛选，
// 撤销 2026-09-16 的「列表恒定全量」决定）：时间范围 / 密钥 / 渠道 / 模型
// 全部进查询串，与 /stats 的参数名一一对应（后端 /logs 的同一套筛选）。
// 两个排障深链（trace_id / status_class）照旧叠加。
// 'all' 是看板工具栏的「不筛选」哨兵值，不带进查询串 —— 后端约定
// 「不传参数＝不筛选」。
function buildParams(): URLSearchParams {
  const params = new URLSearchParams()
  params.set('page', String(page.value))
  params.set('page_size', String(pageSize.value))
  // URL 带来的额外条件（深链过来的 trace / 状态）也要进查询串
  if (props.traceId) params.set('trace_id', props.traceId)
  if (props.statusClass) params.set('status_class', props.statusClass)
  // 看板工具栏的四个筛选（与卡片同一组条件）
  if (props.range) params.set('range', props.range)
  if (props.channelId && props.channelId !== 'all') params.set('channel_id', props.channelId)
  if (props.model && props.model !== 'all') params.set('model', props.model)
  if (props.keyId && props.keyId !== 'all') params.set('key_id', props.keyId)
  return params
}

// 这里原来还有四组东西：三个下拉的候选（分组 / 渠道 / 模型）、筛选条件的持久化、
// 从 URL 恢复额外条件、以及四个 @change 处理函数。2026-09-16 它们搬去了
// views/DashboardView.vue（列表当时恒定全量）；2026-10-26 列表重新纳入筛选后，
// 四个条件以 props 形式传进来，下拉与持久化仍归看板 —— 状态只有一份，
// 只是消费方重新变成了两处（卡片与列表）。

// 深链条件变化的读屏播报文案（见下面 watch 里的说明）
const conditionAnnounce = ref('')

// 六个取数条件（两个深链 + 四个工具栏筛选）统一在一个 watch 里重查并回第一页。
//
// 合并成一个 watch 是刻意的：原先深链与筛选各挂一个 watch，URL 同时带两类
// 参数时同帧触发两次 search() —— load() 只有 loadSeq 作废守卫（不是请求去重），
// 会并发发出两个参数相同的 /logs，首屏最多三次请求（加挂载自带的一次）。
// 一个 watch 同帧多次触发只会跑一次回调（pre-flush 合并），重复请求自然消失。
//
// 深链变化时顺带把「条件变了」说给读屏（2026-10-11）：深链条件可以由面板内部
// 触发（详情里的「只看这条链路」、空表上的「清除排障条件」），也可以由外链带进来。
// 视觉上列表整体换了一批行、上方多/少一枚条件标签，而读屏用户只听到
// 「焦点回来了」—— 不知道视角已经变了。只用**本次回调里深链两个字段确实变了**
// 才更新播报：工具栏筛选变化不该播「排障条件」文案；首屏不播（immediate 无关，
// watch 默认不在挂载时跑——但条件由 URL 恢复发生在 onMounted 之前，
// 第一次真实变化仍然是用户操作）。
watch(
  () => [props.traceId, props.statusClass, props.range, props.channelId, props.model, props.keyId] as const,
  (now, prev) => {
    const deepLinkChanged =
      prev && (now[0] !== prev[0] || now[1] !== prev[1])
    if (deepLinkChanged) {
      const parts: string[] = []
      if (props.traceId) parts.push('只看链路 ' + props.traceId)
      if (props.statusClass) parts.push(props.statusClass === 'error' ? '只看失败' : '只看成功')
      conditionAnnounce.value = parts.length
        ? '排障条件已更新：' + parts.join('，')
        : '排障条件已清除，显示全部最新请求'
    }
    search()
  }
)

// 详情里的「只看这条链路」：原来工具栏上有个 trace_id 输入框，
// 但 trace_id 是从日志详情里才看得到的东西 —— 入口放在看得见它的地方更顺手。
// 条件由看板持有（它还要显示那个可关闭的小标签），所以这里往上抛。
function onlyThisTrace() {
  if (!current.value) return
  emit('update:traceId', current.value.trace_id)
  detailOpen.value = false
  // 关抽屉 + 换列表之后，触发它的那个按钮已经随抽屉一起销毁，焦点会掉回 body。
  // 交给面板容器（它带 tabindex="-1"）；新条件由下面的 aria-live 播报 ——
  // 否则读屏用户只知道「抽屉没了」，不知道列表已经换了内容。
  void nextTick(() => tableWrap.value?.focus())
}

/** 空表上的「清除排障条件」：两个深链条件都归零，列表随之回到全量最新 */
function clearConditions() {
  emit('update:traceId', '')
  emit('update:statusClass', '')
}

// 「仅失败」切换按钮 2026-09-26 应站主要求移除（连同一行的实时状态显示）。
// 面板仍支持 status_class=error 深链：入口只剩 URL 与看板工具栏那个可关闭的小标签，
// 条件仍由看板持有，watch 在 props 上，状态一变列表自动重取并回第一页。

// 复制 Trace ID：排障时它要被贴进日志搜索、聊天工具或上游工单，
// 24 位十六进制手动划选又慢又容易断行漏字符。
// 降级路径与密钥复制共用 utils/clipboard.ts（http 非 localhost 环境照常可用）。
// 成功反馈走原位对勾变形（与密钥页同一套 useCopyFeedback），不再弹顶部消息。
const { copiedKey: copiedWhat, markCopied } = useCopyFeedback()

async function copyTraceId() {
  if (!current.value) return
  if (await writeClipboard(current.value.trace_id)) markCopied('trace')
  else message.warning('复制失败，请手动选择复制')
}

/** 错误原文一键复制：报障时它要原样贴进工单/聊天，划选长报文又慢又容易漏 */
async function copyError() {
  if (!current.value?.error) return
  if (await writeClipboard(current.value.error)) markCopied('err')
  else message.warning('复制失败，请手动选择复制')
}

/** 终端复现 cURL 命令一键复制 */
async function copyCurl() {
  if (!current.value) return
  const cmd = buildCurlCommand({
    origin: window.location.origin,
    protocol: current.value.inbound_protocol || 'openai-chat',
    model: current.value.model_requested || '',
    body: ''
  })
  if (await writeClipboard(cmd)) {
    markCopied('curl')
    message.success('已复制终端 cURL 复现命令')
  } else {
    message.warning('复制失败，请手动选择复制')
  }
}

/** 终端复现测试台代码文本 */
const terminalCurlSnippet = computed(() => {
  if (!current.value) return ''
  return buildCurlCommand({
    origin: window.location.origin,
    protocol: current.value.inbound_protocol || 'openai-chat',
    model: current.value.model_requested || '',
    body: ''
  })
})

/**
 * 抽屉里另外四个「要拿去别处用」的字段（2026-10-11 补）：渠道名 / 密钥名 /
 * 上游模型 / 客户端 IP。
 *
 * 为什么是这四个：它们都是**查别的东西的入口** —— 渠道名要贴进渠道页搜索、
 * 密钥名要贴进密钥页、上游模型要贴进上游控制台或工单、客户端 IP 要贴进
 * 访问日志或防火墙。而抽屉是锁宽的（键盘用户还不好划选），一个一个手打
 * 很容易错一个字符。
 *
 * 没有给「请求模型」加：那两个在页面上随处都有、且是点出来的
 * （不是打出来的），复制价值低。也没有给 trace_id 之外加第二个「只看这条链路」——
 * 一个入口够了。
 *
 * key 用 `field:<名字>` 而不是给每个字段起一个标识符：markCopied 的 state 是
 * 一个字符串，加字段时不必再回来多写一个常量。
 */
async function copyField(text: string | undefined | null, field: string) {
  const v = (text || '').trim()
  if (!v || v === '-') return
  if (await writeClipboard(v)) markCopied('field:' + field)
  else message.warning('复制失败，请手动选择复制')
}

/** 抽屉当前那条日志的瀑布行：computed 缓存，模板的 v-if（画不画）与
 *  v-for（画什么）共用同一份结果，不再每次渲染都重新算两遍 */
const waterfallRows = computed(() => (current.value ? latencyWaterfall(current.value) : []))
const waterfallTicks = computed(() => (current.value?.total_ms ? latencyTicks(current.value.total_ms) : []))

// 加载失败必须留下痕迹：只弹一个转瞬即逝的 message 的话，
// 表格紧接着显示「暂无数据」，用户会以为这段时间本来就没有调用
const loadError = ref('')

/**
 * 取最新一页（第一页就是最新的那批）。
 *
 * silent 用于实时推送触发的重取：不显示加载态（否则表格每隔一两秒就变暗一次）、
 * 失败不弹提示也不清空列表 —— 一次网络抖动不该把用户正在看的日志抹掉。
 *
 * 请求序号（loadSeq）只让**最后一次**请求的结果落地。这不是防御性代码，
 * 是实测出来的：从前筛选从「deepseek（5562 条）」切到「glm（0 条）」时，两个查询
 * 会并发在途，大的那个更慢，返回时把新结果盖掉 —— 界面成了「卡片 0、列表 5562」，
 * 而且它会一直错到下一次操作。有了序号，谁先谁后都不影响最终显示。
 * （列表不再吃筛选之后这种并发少了一路，但翻页与深链切换仍会并发。）
 *
 * silent 这一路还会做一件事：比对重取前后多出来的是哪几行，交给 markFresh 扫光。
 * 带深链时新日志符不符合条件只有服务端知道（这里不重复实现筛选语义），
 * 所以只能整批重取；「哪几行是新的」用 id 差集算，不靠位置猜。
 */
let loadSeq = 0

// ---- 静默重取失败的留痕（2026-10-11）----
//
// 静默那条路（实时推送触发的重取）以前失败得一声不吭：`if (silent) return`
// 把错误整个吞掉。一次网络抖动确实不该弹提示，但**连续**失败是另一回事 ——
// 那时屏幕上的数字与列表会一直停在几分钟前，看起来却和「刚刷新过」完全一样，
// 用户会据此得出错误结论（「今天就这么点请求」）。
//
// 所以连续失败达到阈值就把 loadError 写进去，直接复用 DataState 现成的
// 「顶部告警 + 保留数据 + 重试按钮」那条分支（DataState.vue 的 error && hasData），
// 不新增组件、也不清空用户正在看的内容。弹窗另加 10 分钟限流：
// 持续失败时不能每秒弹一次 —— 那比不提示更烦（限流写法照抄上面的队列丢弃告警）。
const SILENT_FAIL_LIMIT = 3
const SILENT_ALERT_MS = 10 * 60 * 1000
let silentFailures = 0
let lastSilentAlertAt = 0

async function load(opts: { silent?: boolean } = {}) {
  const silent = !!opts.silent
  const seq = ++loadSeq
  if (!silent) loading.value = true
  if (!silent) loadError.value = ''
  // 映射表随手动刷新一起重取（live 的静默路径不必 —— 映射不是行数据）；
  // 失败在 composable 里已降级为内置/快照显示，不影响列表本身
  // 映射表只在首次进入时拉一次（非强制 = 复用内存副本）。原来这里传 true，
  // 于是每一次**非静默**取数（翻页、改每页条数、排序、深链条件变化、
  // 点刷新、点重试）都额外发一次 GET /client-aliases —— 那个接口不分页、
  // 每行还带完整图标 data URI，连翻十页就是十次全表传输。
  // 映射只在设置页修改，而设置页保存后自己会强制重取（共享单例），
  // 日志面板不需要为别处的修改买单（2026-10-19 审查发现）。
  if (!silent) loadClientAliases()
  // 用户主动重取会把整屏内容换掉：这时候还没飞完的亮带下面已经不是原来那一行了，
  // 得赶紧收掉（否则它会停在某个「碰巧在这个位置」的行上闪完剩下的时间）。
  // silent 那条路不能清：那正是要标出新行的路径。
  if (!silent) {
    freshIds.value.clear()
    fxTargets.value = []
  }
  // silent 是实时推送独有的路径（useLive.createThrottledLiveReloader 是唯一调用点），
  // 所以「多出来的行」必然是刚入库的那几条，不会是筛选切换带来的整屏替换
  const before = silent ? new Set(rows.value.map((r) => r.id)) : null
  try {
    const res = await api.get<Paged<RequestLog>>('/logs?' + buildParams().toString())
    // 已经有更新的请求发出去了：这次的结果（以及它的错误、它的 loading）都作废
    if (seq !== loadSeq) return
    rows.value = res.items || []
    total.value = res.total || 0
    // 取到了数据：连续失败计数归零，并把静默失败留下的那条告警收掉。
    // 成功分支必须清 loadError —— 原来只在**非静默**请求开始时清，
    // 于是静默重取成功之后那条红色告警会一直挂在表格上方（粘住的告警）。
    silentFailures = 0
    loadError.value = ''
    // 首屏落地：从这一刻起，实时推送标出来的行才真的是「新来的」
    if (!silent) loadedOnce = true
    if (before) markFresh(rows.value.filter((r) => !before.has(r.id)).map((r) => r.id))
  } catch (e: any) {
    // 已经有更新的请求发出去了：这次失败也作废（它要报的问题可能已经被后来者解决）
    if (seq !== loadSeq) return
    const text = e?.message || '加载失败'
    if (silent) {
      silentFailures++
      if (silentFailures >= SILENT_FAIL_LIMIT) {
        loadError.value = `日志刷新已连续失败 ${silentFailures} 次，以下是最后一次成功取到的记录`
        if (Date.now() - lastSilentAlertAt > SILENT_ALERT_MS) {
          lastSilentAlertAt = Date.now()
          message.error(text)
        }
      }
      return
    }
    loadError.value = text
    message.error(text)
  } finally {
    // 熄灯的责任跟着「谁点的灯」走，不跟着「谁最新」走（第三轮审查 F-中2）：
    // 非静默的这次请求可能已经被随后的静默重取顶掉（seq 不再最新），数据
    // 该作废，但 loading 是它点亮的 —— 它要是也放手，就没有人再熄这盏灯，
    // 按钮会一直转下去（antd 的 loading 按钮还会把点击吃掉，刷新都点不动）。
    // 静默那条路则完全不碰 loading：它本来就不该让屏幕闪骨架。
    if (!silent) loading.value = false
  }
}

function search() {
  page.value = 1
  // 换了视角（深链条件、排序）：第 1 页会重新取数，攒下的计数没有意义了
  pendingNew.value = 0
  load()
}

// 看板工具栏上的「刷新」要连列表一起刷（一页一个刷新按钮，
// 而不是「上面那个刷卡片、下面这个刷列表」两个都叫刷新）。
// 用 defineExpose 而不是再加一个 refreshToken prop：这里就是「叫它重取一次」，
// 传一个计数器反而让人以为它是个状态。
//
// exportQuery() 曾在这里对外暴露，供工具栏的「导出 CSV」使用（导出必须与列表
// 同一份条件，只去掉分页）。该按钮已移除（2026-10-27），函数随之删除 ——
// 留着一个没人调用的导出入口，下一个人会以为导出功能还在。
defineExpose({ reload: () => load() })

// 空列表的文案分三种：带深链时是被那两个条件滤空的（要告诉用户怎么退回去）、
// 实时连接断了时是「看不到新记录」而不是「没有记录」、其余才是真的一条日志都没有。
// 原来只有前两种（第一种覆盖后两种），因为列表总在筛选之下；现在「全量最新」
// 是默认视角，一进来就空着的情况必须说清是「还没有调用」，否则看起来像坏了。
//
// 断线那一支是 2026-10-11 补的：连不上实时推送时，说「发起一次调用后这里会
// 实时出现记录」是把用户往错方向引 —— 他会去查渠道和上游，而问题在连接上。
const emptyText = computed(() => {
  if (props.traceId || props.statusClass) {
    return '当前排障条件下没有日志：点上方的条件标签即可回到全部最新请求'
  }
  if (!liveConnected.value) {
    return '实时连接已断开，暂时看不到新记录；连接恢复后会自动继续'
  }
  return '还没有请求日志；发起一次调用后，这里会实时出现记录'
})

// 详情直接用列表行数据：列表接口返回的字段已经完整，
// 报文相关展示移除后，也不必再为它请求 /logs/:id。
//
// 唯一的例外是深链（?log=123，2026-10-11）：那一条不一定在当前这一页上
// （第 7 页的、或早就被新的请求挤出第 1 页的），所以只有此时才去请求
// /logs/:id —— 那个接口一直都在（backend/internal/api/admin.go 的 logDetail），
// 只是界面上的唯一入口是「从列表点开」，于是从没被前端用过。
function openDetail(row: RequestLog) {
  current.value = row
  detailOpen.value = true
  // URL 跟着走：抽屉里显示的那一条就是「当前视角」的一部分，复制地址给别人
  // 就能打开同一条。用 emit 交给看板写（query 由看板持有）。
  emit('update:logId', row.id)
}

/** 关抽屉时把 ?log= 一起清掉（否则刷新页面抽屉又弹回来，像是关不掉） */
function closeDetail() {
  detailOpen.value = false
  if (props.logId != null) emit('update:logId', null)
}

// 深链打开：?log=123 进来时直接展开那一条。
//
// 三级降级：先在本页行里找（绝大多数情况，零请求）→ 找不到就按 id 拉一次
// → 拉不到（不存在 / 已被保留期清理）就说清楚并清掉 URL 参数。
// 不静默失败：用户是点了别人给的链接来的，什么都不发生会让人以为链接坏了。
watch(
  () => props.logId,
  async (id) => {
    if (id == null) return
    if (current.value?.id === id && detailOpen.value) return
    const local = rows.value.find((r) => r.id === id)
    if (local) {
      current.value = local
      detailOpen.value = true
      return
    }
    try {
      const res = await api.get<{ log: RequestLog }>('/logs/' + id)
      if (res?.log) {
        current.value = res.log
        detailOpen.value = true
      } else {
        throw new Error('empty')
      }
    } catch {
      emit('update:logId', null)
      // 措辞按「两种可能」写：用户拿到链接时不知道是哪种，也不该去猜
      message.warning('这条日志不存在或已过保留期，无法打开')
    }
  },
  { immediate: true }
)

// ---- 行的键盘可达性（2026-10-11）----
//
// 原来唯一的入口是「操作」列那枚图标按钮，而一页有 20/50/100 行 ——
// 想打开第 40 行的详情，纯键盘用户要按 40 次 Tab（每行还有别的可聚焦控件时更多）。
//
// 做法是 roving tabindex：整张表在 Tab 序里只占**一个**停靠点（当前行 tabindex=0，
// 其余 -1），进入后用 ↑ / ↓ 在行间移动，回车打开详情。这是网格/列表类控件的
// 标准键盘模型，也是「一屏可聚焦控件数量」不随数据量增长的关键。
//
// 行上的 aria-label 给的是「这一行是什么 + 回车能做什么」的摘要：
// 焦点落在行上时读屏会念这一句，而不是让用户自己用表格导航键逐格读
// （那是给「细读某一行」用的另一套操作，两种都还在）。
const activeRowIndex = ref(0)

/**
 * Tab 序里那一行的下标。
 *
 * 为什么要有这一层夹取而不是直接用 activeRowIndex：列表会整体换掉
 * （翻页、排序、深链切换、静默重取），换完之后原来的下标可能越界 ——
 * 那时没有任何一行是 tabindex=0，整张表就从 Tab 序里消失了
 * （键盘用户再也进不去）。夹回第 0 行最省事，也符合「刚换了一批数据，
 * 从第一条开始」的直觉。
 */
const tabRowIndex = computed(() =>
  activeRowIndex.value < rows.value.length ? activeRowIndex.value : 0
)

/** 把焦点送到第 index 行的 <tr> 上（roving tabindex 的移动端） */
async function focusRowAt(index: number) {
  if (index < 0 || index >= rows.value.length) return
  activeRowIndex.value = index
  await nextTick()
  const key = rows.value[index]?.id
  if (key === undefined) return
  tableWrap.value
    ?.querySelector<HTMLElement>(`tr[data-row-key="${key}"]`)
    ?.focus()
}

function rowSummary(record: RequestLog): string {
  return (
    '请求 ' + fmtTimeCompact(record.created_at) +
    '，模型 ' + (record.model_requested || '未知') +
    '，状态 ' + record.status_code +
    // 「点击或按回车」：2026-10-27 起鼠标也走这条路（操作列移除）。
    // 读屏用户听到的是「这一行能打开详情」以及怎么开，所以两种入口都要说
    '。点击或按回车查看调用详情'
  )
}

/**
 * a-table 的 custom-row：给每一行加上 roving tabindex、焦点跟踪与按键处理。
 *
 * 注意 index 用的是**渲染顺序**（antd 传进来的那个），而 rows 就是渲染顺序 ——
 * 两者一致，所以 ↑ / ↓ 的位移与视觉顺序相同（列表恒定「最新在前」或按排序取值，
 * 无论哪种，rows 的顺序就是屏幕上看到的顺序）。
 */
function rowProps(record: RequestLog, index: number) {
  return {
    tabindex: index === tabRowIndex.value ? 0 : -1,
    'aria-label': rowSummary(record),
    // 单击打开详情（2026-10-27：操作列移除后，行就是入口）。
    //
    // 用单击而不是双击：这个表里没有别的「单击该做别的事」的元素
    // （图标的 title 是悬停提示、不是点击动作），双击只会让入口多一步而无收益，
    // 且双击在触屏上不可发现。
    //
    // 需要让开的情况：
    //   · 点在可交互元素上（将来若给某格加按钮/链接）—— 让给那个元素；
    //   · 用户正在选中文字准备复制（报文/错误原文要拿去搜是最常见的动作）——
    //     选择非空就不算「点行」。
    onClick: (e: MouseEvent) => {
      const target = e.target as HTMLElement | null
      if (target?.closest('a, button, input, select, textarea, [role="button"]')) return
      // 拖选（选中了表内文字）时不触发：window.getSelection() 在大多数浏览器里
      // 对表格单元格的选择也会返回非折叠的 Range
      const sel = window.getSelection()
      if (sel && !sel.isCollapsed && sel.toString().trim() !== '') return
      openDetail(record)
    },
    onFocus: () => {
      activeRowIndex.value = index
    },
    onKeydown: (e: KeyboardEvent) => {
      const isInput = e.target instanceof HTMLElement && /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName)
      if (isInput) return
      if (e.key === 'Enter' || e.key === ' ') {
        e.preventDefault()
        openDetail(record)
        return
      }
      if (e.key === 'ArrowDown' || e.key === 'j') {
        e.preventDefault()
        void focusRowAt(index + 1)
        return
      }
      if (e.key === 'ArrowUp' || e.key === 'k') {
        e.preventDefault()
        void focusRowAt(index - 1)
        return
      }
      if (e.key === 'c' && !e.metaKey && !e.ctrlKey && record.trace_id) {
        e.preventDefault()
        void writeClipboard(record.trace_id).then(() => {
          message.success('已复制 Trace ID')
        })
      }
    }
  }
}

// ---- 详情抽屉里在相邻记录之间移动（2026-10-11）----
//
// 排障的常态是「连着看几条」：原来打开一条之后只能关掉、回列表、再找下一行 ——
// 每看一条都要重新定位一次。现在抽屉里给上一条/下一条按钮，并支持 ↑ / ↓。
//
// 用 document 上的监听而不是绑在抽屉内容上：焦点进入抽屉时落在抽屉容器上
// （antd 自己的焦点管理），内容里的元素不是它的祖先，绑在内容上收不到事件。
// 只在抽屉开着时生效，且让开输入框 —— 将来抽屉里若加了搜索框，
// 方向键该归它。
const detailIndex = computed(() =>
  current.value ? rows.value.findIndex((r) => r.id === current.value?.id) : -1
)

function goDetail(dir: -1 | 1) {
  const i = detailIndex.value
  if (i < 0) return
  const next = rows.value[i + dir]
  if (!next) return
  current.value = next
  // URL 跟着换（而不是留着上一条的 id）：否则刷新页面会打开**另一条**，
  // 而用户以为自己看到的就是地址里那一条
  emit('update:logId', next.id)
}

function onDetailKeydown(e: KeyboardEvent) {
  if (!detailOpen.value) return
  const t = e.target as HTMLElement | null
  if (t && /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName)) return
  if (e.key === 'ArrowUp') {
    e.preventDefault()
    goDetail(-1)
  } else if (e.key === 'ArrowDown') {
    e.preventDefault()
    goDetail(1)
  }
}

// 抽屉标题带上这一条的身份：固定的「调用详情」在多开/截图讨论时说不清是哪一条
const detailTitle = computed(() =>
  current.value
    ? fmtTime(current.value.created_at) + ' · ' + (current.value.model_requested || '未知模型')
    : '调用详情'
)

// 耗时分级与悬停说明在 components/latency.ts（档位阈值被契约检查锚定）。

/** 「任务耗时」列里两行数值的悬停说明：先说这行是哪个数，再说这一档的判据 */
function durTitle(name: string, ms: number | null | undefined, kind: 'first' | 'total' = 'total') {
  return name + '：' + latencyTitle(ms, kind)
}

function statusColor(code: number) {
  if (code >= 200 && code < 300) return 'green'
  if (code === 429) return 'orange'
  if (code >= 400) return 'red'
  return 'default'
}

/** 状态徽标的悬停说明：颜色不是唯一线索（读屏与色觉障碍下同样可分辨） */
function statusTitle(code: number) {
  if (code >= 200 && code < 300) return '2xx：调用成功'
  if (code === 429) return '429：触发限流（本站限速或上游拒绝）'
  if (code >= 400) return code + '：调用失败，详情看「错误」一栏'
  return code + '：非成功响应'
}

// 命中率分母为全部输入 = 未命中 + 命中 + 缓存写入，与看板口径保持一致
function cacheRate(row: RequestLog) {
  const denom = row.prompt_tokens + row.cached_tokens + row.cache_creation_tokens
  if (denom <= 0) return '-'
  return ((row.cached_tokens / denom) * 100).toFixed(2) + '%'
}

// 词元格的悬停说明：四个数挤在一格里，图标只能表达「这是哪一类」，
// 具体是多少、命中率怎么算出来的，都在这里说清（表头里原来那行括号
// 「（输入/输出/缓存）」就是干这个的，改版后挪到这里）。
// 缓存写入也列出来：命中率的分母是「未命中 + 命中 + 缓存写入」，
// 少了这一项，用户拿输入词元去除会算不拢。
function tokenTitle(row: RequestLog) {
  return (
    '输入 ' + fmtTokens(row.prompt_tokens) +
    ' · 输出 ' + fmtTokens(row.completion_tokens) +
    ' · 缓存命中 ' + fmtTokens(row.cached_tokens) +
    ' · 缓存写入 ' + fmtTokens(row.cache_creation_tokens) +
    ' · 命中率 ' + cacheRate(row)
  )
}

// 输出速度（词元/秒）：判据在 components/speed.ts —— 只有一个含义
// 「输出词元 ÷ 首字后生成时段」，量不到生成时段时返回空串、单元格显示 —，
// 悬停说明讲清是哪种量不到（五种原因见下面的 speedMissTitle）。
// 返回空串不猜数：换分母（总耗时）凑出来的数含排队与首字等待，比没有数更误导。
function tokPerSec(row: RequestLog): string {
  return speedText(row)
}

// 「—」的悬停说明：说清为什么量不到，而不是让人以为是没数据。
// 窗口类的几种把实测的窗口摆出来 —— 站主可以自己判断这一行值不值得再查。
function speedMissTitle(row: RequestLog) {
  switch (speedMissReason(row)) {
    case 'oneShot':
      // 有交付观测且只读到一次：上游把整段正文一次发出（不是「猜」，是读循环记的事实）
      return '算不出速度：上游把整段正文一次发出（正文只读到 1 个分块），量不到生成时段'
    case 'implausible': {
      // 窗口够长，但按词元数算出来的速度超过物理上限：多半是词元数与窗口对不上
      const span = (row.last_byte_ms || 0) - (row.first_byte_ms || 0)
      const rate = span > 0 ? Math.round(row.completion_tokens / (span / 1000)) : 0
      return (
        '算不出速度：按 ' +
        fmtMs(span) +
        ' 的窗口算是 ' +
        fmtTokens(rate) +
        ' t/s，超过物理上限（1000 t/s），窗口或词元数不可信'
      )
    }
    case 'burst': {
      if (row.body_reads > 0) {
        // 有观测：窗口就是实测的送达跨度
        const span = (row.last_byte_ms || 0) - (row.first_byte_ms || 0)
        if (span <= 0) {
          return '算不出速度：首字与末块落在同一毫秒（只读到 ' + fmtTokens(row.body_reads) + ' 个分块），量不到生成时段'
        }
        return '算不出速度：可用的窗口只有 ' + fmtMs(span) + '（不足 200ms），量到的是尾包传输'
      }
      // 没有观测的历史行：窗口是「总耗时 − 首字」这个近似
      const win = (row.total_ms || 0) - (row.first_byte_ms || 0)
      if (win <= 0) return '算不出速度：首字与收尾落在同一毫秒，量不到生成时段'
      return '算不出速度：可用的窗口只有 ' + fmtMs(win) + '（此行没有交付观测，按总耗时 − 首字近似，不足 200ms）'
    }
    case 'noStream':
      return '算不出速度：非流式请求，响应头与整段正文一起到达'
    case 'noOutput':
      return '算不出速度：这次请求没有输出词元（多为失败请求）'
    case 'noTime':
      return '算不出速度：没有量到耗时'
    default:
      return ''
  }
}

// 速度的悬停说明：把分子分母摊开，速度怎么来的一眼可查。
// 两种写法（有数 / 量不到）与 tokPerSec 同进同退 —— 有数就一定说得出分母；
// 有数的两种来源（实测送达跨度 / 历史行的近似）也分开写，别把近似说成实测。
function speedTitle(row: RequestLog) {
  const r = speedOf(row)
  if (r) {
    const denom =
      row.body_reads > 0
        ? '首字后生成 ' + fmtMs(r.denomMs)
        : '首字后窗口 ' + fmtMs(r.denomMs) + '（此行没有交付观测，按总耗时 − 首字近似）'
    return '输出 ' + fmtTokens(row.completion_tokens) + ' 词元 ÷ ' + denom
  }
  if (isOneShotStream(row)) {
    return `上游将输出的 ${fmtTokens(row.completion_tokens)} 词元一次性全部返回，量不到逐帧生成时段`
  }
  return speedMissTitle(row)
}

// 客户端显示映射：模块级共享状态（设置页改完这里立刻生效）。
// 随列表一起加载 —— 映射表只有几十到几百行，不值得单开加载态。
const { byKey: clientAliasByKey, load: loadClientAliases } = useClientAliases()

// 客户端列的显示名与图标：走统一解析层（components/clientDisplay.ts）。
// 三级来源 —— 用户映射的当前叫法 > 内置 CLIENT_META 的统一叫法 >
// 落库快照名 —— 的优先级矩阵由 clientDisplay.spec.ts 钉住。
// 映射与快照的分工：client_name 落的是「识别当时它自称什么」（事实，
// 不许改写），映射是「现在我想怎么叫它」（当前显示）。
function clientLabel(r: RequestLog) {
  return resolveClientLabel(r.client_id, r.client_name, clientAliasByKey.value)
}

function clientIcon(r: RequestLog): ClientIconSpec {
  return resolveClientIcon(r.client_id, r.client_name, clientAliasByKey.value)
}

// 客户端列的悬停说明：显示名 + 原始 UA。
//
// 只给显示名是浪费一次悬停 —— 名字列里已经写着了；而 UA 是识别的依据，
// 悬停就能核对「为什么它被判成这个客户端 / 为什么没判」，不必开详情。
// 不做二次截断：title 是用户主动悬停才出现的，长度不构成负担，而截断
// 会引入「截了多少」这个没人能记住的隐藏状态。
function clientTitle(r: RequestLog) {
  const label = clientLabel(r)
  if (r.client_ua && r.client_ua !== label) return label + '：' + r.client_ua
  return label
}

// 计价时刻：快照里存的是 RFC3339（如 2026-09-14T09:58:08+08:00），原样摆出来是给机器看的
// —— T 分隔、带秒级以上的偏移量，和同一行里的其他文案不是一种语气。
// 这里把它改成与日志列表列一致的 YYYY-MM-DD HH:mm:ss，但**不做时区换算**：
// 那个偏移量正是服务器判定「工作日高峰」时用的时钟（时段规则按服务器本地时区判断），
// 换成访客所在时区后 09:58 会显示成 01:58，跟同一行的时段标签对不上。
// 只有访客时区与快照不一致时，才把偏移量补在括号里，免得墙上时间被误读成本地时间。
function fmtTimeAt(t: string) {
  if (!t) return '—'
  const m = /^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2}:\d{2})(?:\.\d+)?(Z|[+-]\d{2}:?\d{2})$/.exec(t)
  // 形态不认识时退回按浏览器时区解析：显示原文比显示 ISO 串更糟
  if (!m) return fmtTime(t)
  const wall = m[1] + ' ' + m[2]
  const off = m[3]
  const offMin =
    off === 'Z'
      ? 0
      : (off[0] === '-' ? -1 : 1) * (Number(off.slice(1, 3)) * 60 + Number(off.slice(-2)))
  // getTimezoneOffset 返回的是「UTC 减本地」，符号与 RFC3339 相反，这里取反后再比
  if (offMin === -new Date().getTimezoneOffset()) return wall
  const abs = Math.abs(offMin)
  return wall + ' (UTC' + (offMin < 0 ? '-' : '+') + pad2(Math.floor(abs / 60)) + ':' + pad2(abs % 60) + ')'
}

// fmtMs 在 components/latency.ts（秒值补齐两位小数被契约检查锚定）。

// 词元超过 1K 后改用 K 显示：列宽有限，4457 这种原始数字扫一眼读不出量级。
// 与 fmtMs 同一档阈值（>=1000），但这里按两位小数截断而不是四舍五入 ——
// 4.457K 显示 4.45K，避免展示值比真实用量大。
function fmtTokens(v: number | null | undefined) {
  if (v == null || !Number.isFinite(v)) return '-'
  if (v < 1000) return String(v)
  return (Math.floor(v / 10) / 100).toFixed(2) + 'K'
}

// 费用：符号取这条日志自己的币种快照（渠道后来改了币种也不影响历史行），
// 不做任何换算 —— 人民币渠道的钱就是人民币。
//
// 小数位固定四位（站主 2026-10-27 要求）。以前交给 utils/money.ts 的
// costText 按量级分档（<0.01 六位、否则四位），在别处是对的，但在这张
// **竖着扫的列表**里是反效果：同一列里一行四位、一行六位，小数点对不齐。
//
// 固定四位的代价：小于 0.00005 的费用显示成 0.0000（最便宜一单约 0.000938，
// 四位下是 0.0009）。要看精确值可以点开这一行的详情 —— 详情不传 decimals，
// 走原来的分档规则。
function logCost(record: RequestLog): string {
  return logCostText(record, 4)
}

// 费用为什么是这么多：把当时生效的倍率摊在金额旁边。
// 时段倍率按服务器本地时间命中，用户核对账单时最常问的就是「这笔怎么贵了」。
function costMultiplierTag(row: RequestLog) {
  const s = row.pricing_snapshot
  if (isUnpricedPricing(s)) return { peak: '', fixed: '' }
  if (!s || s.multiplier == null) return { peak: '', fixed: '' }
  const m = Number(s.multiplier)
  if (!m || m === 1) return { peak: '', fixed: '' }
  if (s.peak_applied) {
    return { peak: '×' + m + ' ' + (s.peak_label || '时段倍率'), fixed: '' }
  }
  if (s.multiplier_source === 'fixed') {
    return { peak: '', fixed: '×' + m + ' 固定倍率' }
  }
  return { peak: '', fixed: '' }
}

// 计价一行：把快照里的单价与来源写清楚，便于与「价格试算」对照
function multiplierSourceText(row: RequestLog) {
  return pricingSourceText(row.pricing_snapshot, fmtTimeAt)
}

const pagination = computed(() => ({
  current: page.value,
  pageSize: pageSize.value,
  total: total.value,
  showSizeChanger: true,
  pageSizeOptions: PAGE_SIZE_OPTIONS,
  // 快速跳页（P1-9）：25000 条按 20 条一页是 1260 页，
  // 而分页器只显示 5 个页码 + `•••`（一次跳 5 页）——
  // 「跳到第 800 页」原来只能靠连点 160 次省略号，等于做不到。
  showQuickJumper: true,
  showTotal: (t: number) => '共 ' + t + ' 条',
  onChange: (p: number, ps: number) => {
    page.value = p
    pageSize.value = ps
    // 选了新的每页条数就记住，下次打开页面直接用它
    writeStoredChoice(PAGE_SIZE_KEY, String(ps))
    // 回到第 1 页：攒下的「N 条新日志」提示已经完成使命（第 1 页的新行直接进列表）
    if (p === 1) pendingNew.value = 0
    // 翻页后回到列表顶部（2026-10-11）。滚动条原来停在原处，而第 2 页第 30 行
    // 与第 1 页第 30 行是两个完全不同的位置 —— 用户点「下一页」时看到的是
    // 表格中段，会以为列表没换（尤其是行数相同、只有数字变了的时候）。
    // 换每页条数同理，而且换条数后原来那个 scrollTop 常常越界，浏览器会把它
    // 夹到新底部，落点更随机。
    scrollBodyTop()
    load()
  }
}))

/**
 * 把表体滚回顶部。
 *
 * 滚的是 antd 的 `.ant-table-body` 而不是窗口：这张表有自己的纵向滚动
 * （面板锁高、表体吃剩余高度，见上面 scroll.y 的说明），窗口根本没滚动过。
 * 找不到表体时静默返回 —— 首屏还没渲染出来就翻页是可能的（快速连点）。
 */
function scrollBodyTop() {
  const body = tableBodyEl()
  if (body) body.scrollTop = 0
  // 表体的滚动会让「右边还有没有内容」的提示重新判断（横向未变、纵向位置变了，
  // 阴影只需要在边界上重算），交给现成的节流入口
  syncScrollHintsRaf()
}

/** 提示条上的「回第 1 页」：清掉计数并取第 1 页 —— 与点分页器是同一件事 */
function goFirstPage() {
  page.value = 1
  pendingNew.value = 0
  load()
}

// 实时插入：服务端每秒查一次新日志（id 增量），有就推过来。
//
// 分几种情况（判据抽到 components/logLive.ts，有单测）：
// 1. 没有深链条件、没有工具栏筛选、没有排序、在第一页 —— 直接插到第一行
//    （保留滚动动画，不重绘整页）。四个条件全空时「推到什么就符合什么」；
// 2. 带 trace / 仅失败深链、**有工具栏筛选**（渠道/密钥/模型）、**或者有排序** ——
//    立刻（受 1 秒节流）安静地重取一次当前查询。深链与筛选共用的理据：新日志
//    符不符合条件只有服务端知道，客户端不重复实现一遍筛选语义（以后加一个
//    条件就会漏一处，而且错得很安静；筛选分支是 2026-10-26 列表纳入筛选后补的，
//    不补的话不匹配的新行会插进筛选视图）。排序那一支是 2026-10-11 补的：
//    unshift 会把新行插到最前面，用户刚点的「耗时降序」当场失效，
//    而且排序偏好是持久化的，刷新页面后错序还在 —— 看起来就像排序功能坏了。
//    原来这里也是 setTimeout(1500)：与看板卡片那份同款的人为延迟，重取回来
//    新增行才做入场动画 —— 数字/行的变动因此落在动画结束之后（2026-09-18
//    站主二次反馈的同一根因，见 useLive.createThrottledLiveReloader 的说明）；
// 3. 翻了页 —— 只累计「有 N 条新日志」并给一个回第 1 页的入口：重取会让用户
//    正在看的第二页变成另外一批行，而完全不提示又会让人以为「翻页之后就没有新请求了」。
const liveReloader = createThrottledLiveReloader(() => load({ silent: true }))

// ---- 日志队列丢弃告警（服务端 health 推送）----
//
// 看板上的所有数字都出自日志这条异步写入队列；队列满时服务端会静默丢日志
// （只有后端日志里一条 warn），统计因此「看起来正常」地少算。
// 常驻的水位条 2026-09-26 应站主要求移除了，但「真的丢了必须第一时间喊出来」
// 还在：丢弃计数新增时弹一条 error —— 要在你怀疑「数字怎么对不上」之前提醒你。
type LogQueueInfo = { queued: number; capacity: number; dropped: number }
let lastDropped = 0
let lastDroppedAlert = 0

onLive('health', (data: LogQueueInfo) => {
  if (data.dropped > lastDropped && Date.now() - lastDroppedAlert > 10000) {
    lastDroppedAlert = Date.now()
    message.error(`日志队列已满：新增 ${data.dropped - lastDropped} 条统计被丢弃，看板数字暂时不完整`)
  }
  lastDropped = data.dropped
})

onUnmounted(() => {
  liveReloader.dispose()
  // 入场动效的定时器也要清：它们回调里会写 freshIds，
  // 卸载后再写是在动一个已经不在屏幕上的组件的状态
  for (const t of freshTimers) window.clearTimeout(t)
  freshTimers.clear()
  fxTargets.value = []
  detachBeamWatch()
  // 横向滚动边界提示（滚动走捕获）与余量重摊（改窗口）的两个监听，
  // 摘的就是挂上去的那两个引用；挂起的 rAF 帧与待测量的帧一并取消
  window.removeEventListener('scroll', syncScrollHintsRaf, true)
  window.removeEventListener('resize', onResizeRaf)
  document.removeEventListener('keydown', onDetailKeydown)
  document.removeEventListener('visibilitychange', onVisibleForMeasure)
  syncScrollHintsRaf.cancel()
  onResizeRaf.cancel()
  remeasureRaf.cancel()
})

onLive('logs', (items: RequestLog[]) => {
  if (!Array.isArray(items) || !items.length) return
  // 处置判据抽在 components/logLive.ts（有单测）：'insert' 直接插 / 'reload' 按当前
  // 视角静默重取 / 'count' 只计数。**排序生效时不能再插** —— 这是原来漏掉的一条，
  // unshift 会静默破坏用户刚点的「耗时降序」（且排序是持久化的，刷新后错序还在）。
  // **工具栏筛选生效时同样不能插**（2026-10-26 列表纳入筛选）：不匹配筛选的
  // 新日志 unshift 进来会让列表与筛选框矛盾，由重取保证口径。
  const action = decideLiveInsert({
    page: page.value,
    // 排序功能已移除（2026-10-27），这里恒为空 —— 保留参数是因为
    // decideLiveInsert 的判据里仍有这一条（有单测），将来若恢复排序不必重写
    sort: '',
    traceId: props.traceId,
    statusClass: props.statusClass,
    // 与 buildParams 同一套哨兵判断（'all' = 不筛选，不能算「筛选生效」）
    toolbarFilter: {
      channelId: props.channelId !== 'all' ? props.channelId : '',
      model: props.model !== 'all' ? props.model : '',
      keyId: props.keyId !== 'all' ? props.keyId : ''
    }
  })
  if (action === 'reload') {
    liveReloader.request()
    return
  }
  if (action === 'count') {
    // 去重：同一批推送可能被重连后的补发再送一次（服务端按 id 增量推，这里再兜一层）
    const known = new Set(rows.value.map((r) => r.id))
    pendingNew.value += items.filter((it) => !known.has(it.id)).length
    return
  }
  // 列表的取数条件（时间窗/渠道/密钥/模型）与排序/深链成员资格都由
  // decideLiveInsert 里的 'reload' 分支消化，走到这里的必然是「无条件全量第 1 页」，
  // 新日志必然插在第一行才是对的
  const fresh = items.filter((it) => !rows.value.some((r) => r.id === it.id))
  if (!fresh.length) return
  insertFresh(fresh)
})

// ---- 实时插行：新行直接进列表，并自己把「正在读的那一行」稳住 ----
//
// 2026-09-25 移除「挂起 + 有 N 条新日志，点击查看」那套（原 P1-6，9e9f3b4）。
//
// 它想解决的问题是真的：新行 unshift 到头部，表体内容整体下移一行（44/45px
// 实测），而滚动位置不变 —— 鼠标没动，指的那一行已经换人。但那套做法的判据
// 是「表体滚过、鼠标停在表体上、详情抽屉开着」，任一成立就挂起，而**放手只发生
// 在滚动、鼠标移出表体、抽屉关闭这三个时刻**。于是最常见的姿势 —— 鼠标停在
// 列表上不动（正看着某一行，或在等新行出现）—— 会一直命中「悬停」这一条：
// 新行只攒不落，工具条上挂着「有 N 条新日志」，列表却纹丝不动。用户把鼠标
// 挪开一下才刷新，正是这个原因（站主 2026-09-25 截图反馈「只显示提示，
// 但是列表不更新，鼠标动一下才更新」）。
//
// 新行插到头部**必然**让内容下移一行，这是「最新在最上面」的定义决定的；
// 挂起换来的「不顶走」代价是面板失去实时性，而后者才是它存在的理由。
// 所以现在直接插，位置稳定由下面的 captureAnchor / restoreAnchor 用 JS 显式做。
//
// 为什么不用浏览器原生的滚动锚定（overflow-anchor）。试过，也实测过它在这张表上
// **不生效**，所以不能把注释写成「交给浏览器」：
//   · 最小复现页（div 行 / table 行）在有余量时顶部插入 → Chrome 会补偿
//     scrollTop（Δ 一行），被跟踪的行位置不动；
//   · 同一套判据放进本项目的日志表（纯 DOM 插入、绕过 Vue；余量 344px 充足；
//     祖先链上没有任何 overflow-anchor:none）→ scrollTop 不变、被跟踪的行
//     下移 44px，即**没有补偿**。
//   · 逐个排除过固定列 sticky、table-layout、.log-table 的 overflow:hidden、
//     强制 overflow-anchor:auto 四种因素，全部仍然不补偿 —— 具体成因在
//     Chromium 内部，不宜再猜。
// 结论：与其依赖一个在这张表上被证伪的浏览器行为，不如自己量、自己补 ——
// 下面这段是确定性的，且不依赖任何浏览器内部策略。
//
// 锚点的选取与「用户正在读哪一行」对齐：取视口内**第一个仍可见的行**
// （含只露出一半的），记住它相对表体顶部的偏移；渲染完成后把 scrollTop 补偿
// 回去，这一行就还停在原来的位置。
//
// 只在用户已经滚动过（scrollTop > 0）时才补偿：停在顶部时用户要看的正是
// 「刚进来的那几条」，把视口往下推 44px 反而把它们藏起来了。
function insertFresh(fresh: RequestLog[]) {
  const body = tableBodyEl()
  // 插行前先量锚点（此刻 DOM 还是旧的）
  const anchor = body ? captureAnchor(body) : null

  rows.value = [...[...fresh].reverse(), ...rows.value].slice(0, pageSize.value)
  total.value += fresh.length
  markFresh(fresh.map((r) => r.id))

  // 列宽只量刚插进来的这几行，不再整页量（见下面的说明与 measuredW）。
  // 放在 nextTick 之后：这一拍 DOM 里才有那些 <tr>。
  nextTick(() => remeasureInserted(fresh.map((r) => r.id)))

  if (body && anchor) restoreAnchor(body, anchor)
}

/** 后台标签页里攒下的「回来要全量量一次」请求（见 remeasureInserted） */
let pendingFullMeasure = false

/**
 * 实时插行的增量列宽重测：只量新插入的行。
 *
 * 为什么值得单独开一条路（2026-10-11 性能收口）：整页量一次是
 * 「行数 × 列数」次 getBoundingClientRect —— 50 行 × 12 列 = 600 次强制布局，
 * 而直播高峰每秒都能推进来一批，一秒 550 次强制布局在低配设备上是肉眼可见的卡。
 * 增量路径只读新行（通常 1–2 行 × 12 列 = 12–24 次），差两个数量级。
 *
 * 宽度不会被「量窄」：measuredW 里留着这一页已量到的内容宽，增量结果与它取大者
 * （见 remeasureColumns）。所以列宽仍然只增不减，直到下一次全量测量重置累计。
 *
 * 标签页在后台时不量：此时不做布局，量出来的几何没有意义（Chrome 还会把
 * 后台页的布局推迟），而且用户看不见。改为记一个标记，回到前台时全量量一次 ——
 * 否则后台期间插进来的行永远不参与列宽，回来看到的是一张按旧数据定宽的表格。
 */
function remeasureInserted(ids: number[]) {
  if (document.hidden) {
    pendingFullMeasure = true
    return
  }
  const wrap = tableWrap.value
  if (!wrap) return
  const els = ids
    .map((id) => wrap.querySelector<HTMLElement>(`tr[data-row-key="${id}"]`))
    .filter((el): el is HTMLElement => !!el)
  if (!els.length) return
  remeasureColumns(els)
}

// 回到前台补一次全量：见 remeasureInserted 里的说明
function onVisibleForMeasure() {
  if (document.hidden || !pendingFullMeasure) return
  pendingFullMeasure = false
  remeasureRaf()
}

type RowAnchor = { key: string; top: number }
type MaybeRowAnchor = RowAnchor | null

function tableBodyEl(): HTMLElement | null {
  return tableWrap.value?.querySelector<HTMLElement>('.ant-table-body') ?? null
}

/** 量出「视口内第一个可见行」的 key 与它相对表体顶部的偏移 */
function captureAnchor(body: HTMLElement): MaybeRowAnchor {
  if (body.scrollTop <= 0) return null
  const base = body.getBoundingClientRect()
  const trs = body.querySelectorAll<HTMLElement>('tr[data-row-key]')
  for (const tr of trs) {
    const r = tr.getBoundingClientRect()
    // 第一个「下边缘还在表体顶边之下」的行 = 视口里最上面那一行（可能只露一半）
    if (r.bottom > base.top) {
      const key = tr.getAttribute('data-row-key')
      if (!key) return null
      return { key, top: Math.round(r.top - base.top) }
    }
  }
  return null
}

/**
 * 把锚点行还原到插入前的位置。
 *
 * 分两拍做而不是一个 nextTick：antd 的表格在数据变化后要跨若干次渲染才把
 * 行摆到位（实测 nextTick 时高度已变但行位置偶尔仍是旧的）。第一拍在
 * nextTick 后量，量不到那一行（或偏移还没变）就等下一帧再量一次 ——
 * 补偿必须发生在**浏览器已经按新布局排完**之后，早一步算出来的差值没有意义。
 */
function restoreAnchor(body: HTMLElement, anchor: RowAnchor, attempt = 0) {
  const apply = () => {
    const tr = body.querySelector<HTMLElement>(`tr[data-row-key="${anchor.key}"]`)
    if (!tr) {
      // 行被挤出了当前页（理论上不会：锚点在视口顶部，而插行只从**尾部**裁剪）
      return
    }
    const base = body.getBoundingClientRect()
    const now = Math.round(tr.getBoundingClientRect().top - base.top)
    const delta = now - anchor.top
    if (delta !== 0) {
      // 夹住上下界：贴底时补偿不足一行是正常的（没有余量可补），
      // 不夹的话 scrollTop 会被设成一个越界值、被浏览器改回来，白算一次
      const max = body.scrollHeight - body.clientHeight
      body.scrollTop = Math.min(Math.max(body.scrollTop + delta, 0), max)
    }
  }
  nextTick(() => {
    apply()
    // 第二拍兜底：第一次量到的偏移若还没落定，下一帧再补一次差值
    if (attempt === 0) {
      requestAnimationFrame(() => nextTick(() => restoreAnchor(body, anchor, 1)))
    }
  })
}

// 滚动只影响「左右还能不能滚」的提示；窗口宽窄变化还要把余量重新均摊 ——
// 内容紧宽（baseW）不随窗口变，重摊是纯算术，不必重新量内容。
// 两个监听分开挂，卸载时也按同一个引用摘（此前注册 onScrollOrResize、
// 摘 syncScrollHints，引用对不上等于从没摘干净 —— 面板常驻所以没暴露过）。
//
// 均摊若写了列宽，要经 Vue 重渲染才落到 DOM：同步去量滚动状态与亮带，
// 读到的都是旧列宽（resize 一事件一帧地连发，每帧都差一拍）。所以
// 两个读取都排到 nextTick —— 没写列宽时 nextTick 里量到的也是新布局，
// 代价只是一次微任务。
//
// 挂到 window 的是 rAF 节流版（节流器的说明见 remeasureColumns 下方的
// rafThrottle）：resize 事件连发时每帧最多重摊一次，distribute 里的
// clientWidth 读取不再逐事件强制布局。
/**
 * 读表体可用宽并写入 tableWidth（响应式列显隐的输入）。
 *
 * 与 distribute() 读的是同一个元素、同一个口径（clientWidth 已扣除纵向
 * 滚动条）：两处若用不同的量法，「宽度够不够显示某列」与「余量怎么摊」
 * 会在 1~8px 的范围内给出不一致的结论，表现为列刚藏完又冒出来。
 *
 * 返回宽度是否发生变化 —— 变了才会触发列显隐重算与重渲染，
 * 拖动窗口时每帧都调，不变就不该写 ref。
 */
function syncTableWidth(): boolean {
  const body = tableWrap.value?.querySelector<HTMLElement>('.ant-table-body')
  const w = body?.clientWidth || 0
  if (w === tableWidth.value) return false
  tableWidth.value = w
  return true
}

function onResize() {
  syncTableWidth()
  if (distribute()) nextTick(repositionBeams)
  nextTick(syncScrollHints)
}
const onResizeRaf = rafThrottle(onResize)

onMounted(() => {
  // 渠道图标由看板取好传下来，这里只负责取列表。
  // 首次挂载不经过 watch（它只在 props 变化时触发），所以这一次必须显式取。
  load()
  // 列表字体（Harding-Regular.ttf）就绪前，量到的是回退字体的宽度 ——
  // 两者字宽不同，按回退字体算出的列宽会偏窄。字体到了要重量一次。
  document.fonts?.ready.then(() => nextTick(remeasureColumns))

  // 首屏就把容器宽读进来：resize 事件只在窗口变化时触发，而首帧从不触发 ——
  // 不读的话窄屏首次进页面会先按「宽屏全列」渲染一遍，等用户碰一下窗口才收起。
  // 放在 nextTick 里：表体是 antd 挂载后才渲染的，同步读会拿到 null。
  nextTick(syncTableWidth)

  // 横向滚动的边界提示。列宽是量出来的、行数还会随实时推送变，
  // 所以「能不能往右滚」在每个可能改变它的时机都要重算：
  // 列宽重算后（remeasureColumns 里调）、改窗口（resize）、滚动（scroll）。
  //
  // scroll 用 capture 挂在 window 上就够了，**不需要**再去
  // .ant-table-body 上单独挂一个：scroll 事件虽然不冒泡，但**捕获阶段
  // 会经过所有祖先** —— window 上的捕获监听因此收得到表体发出来的滚动。
  // 本文件上面的扫光亮带（repositionBeams）用的也是同一条，早已验证可行。
  //
  // 这里原本还写了一个「轮询 20 次 × 100ms 等 .ant-table-body 渲染出来再挂监听」
  // 的兜底 —— 那是多余的：表体是 antd 挂载后才渲染的，首帧确实拿不到它，
  // 但 window 捕获监听不依赖拿到它。而轮询版有个真实风险：表体若在 2 秒后才
  // 出现（后端慢、首屏加载失败重试），监听就永远挂不上，阴影从此不再更新。
  // 删掉。
  window.addEventListener('scroll', syncScrollHintsRaf, true)
  window.addEventListener('resize', onResizeRaf)
  // 详情抽屉里的 ↑ / ↓ 换记录（见 onDetailKeydown 的说明：必须挂在 document 上，
  // 因为焦点进抽屉时落在 antd 的容器上，内容里的元素不是它的祖先）
  document.addEventListener('keydown', onDetailKeydown)
  // 后台标签页里攒下的增量列宽测量，回到前台补一次全量（见 remeasureInserted）
  document.addEventListener('visibilitychange', onVisibleForMeasure)
  nextTick(syncScrollHints)
})
</script>

<template>
  <!-- 面板外壳用全站统一的 PanelCard（背景 / 边框 / 圆角 / 内边距），
       但不传 title、也不传 extra：标题栏会说一遍表头已经说清的事，还占 40px；
       去掉之后表体刚好能多放一整行。 -->
  <PanelCard>
    <!-- 面板顶部不再有常驻工具条（2026-09-26 应站主要求移除）：实时状态行与
          「仅失败」开关都删了。这一行只在「有需要说的话」时出现 ——
          排序口径、生效中的排障条件、第 1 页之外攒下的新日志，
          三者共用一条窄提示行，没有内容时整行不渲染（不留空白）。 -->
    <div v-if="traceId || statusClass || pendingText" class="panel-hints">
      <!-- 生效中的排障条件（2026-10-11 从看板工具栏搬回来一份）：
           带 ?status_class=error 打开时，面板里原来完全看不出「只看失败」，
           用户会以为全站都在报错；而唯一的清除入口在屏幕另一端的工具栏上。

           用自绘胶囊 + 真正的 <button>，**不用** a-tag closable：antd 那个关闭图标是
           `<span role="img" tabindex="-1">`（实测），键盘 Tab 不到、回车也触发不了 ——
           而列表非空时空表上的「清除排障条件」按钮不渲染，键盘用户就完全没有
           清除入口了（这一条也是代码审查实测出来的）。 -->
      <span v-if="traceId" class="hint-chip">
        <span class="hint-chip-text" :title="traceId">链路 {{ traceId.slice(0, 8) }}…</span>
        <button
          type="button"
          class="hint-chip-close"
          :aria-label="'清除链路条件 ' + traceId"
          @click="emit('update:traceId', '')"
        >
          <CloseOutlined aria-hidden="true" />
        </button>
      </span>
      <span v-if="statusClass" class="hint-chip">
        <span class="hint-chip-text">{{ statusClass === 'error' ? '仅失败' : '仅成功' }}</span>
        <button
          type="button"
          class="hint-chip-close"
          :aria-label="'清除状态条件，显示全部状态'"
          @click="emit('update:statusClass', '')"
        >
          <CloseOutlined aria-hidden="true" />
        </button>
      </span>
      <!-- 第 1 页之外攒下的新日志。做成按钮而不是纯文字：它是可点的下一步
           （回第 1 页看新记录），触屏与键盘都能用。 -->
      <button v-if="pendingText" type="button" class="pending-new" @click="goFirstPage">
        <ArrowUpOutlined aria-hidden="true" />
        {{ pendingText }}
      </button>
    </div>

    <!-- 排障条件变化的读屏播报（见 script 里的说明） -->
    <p class="sr-only" aria-live="polite">{{ conditionAnnounce }}</p>

    <!-- 首屏不再把整张表换成一个居中的转圈面板（2026-10-11 改）。
         原来 DataState 的 loading 档会在首屏把表格整个换成 spinner，等数据到了
         才渲染表头与表体 —— 那一刻表格从「一个转圈」变成「39px 表头 + N 行」，
         高度突变，看板下方的内容整体下移，而且列宽要等首帧渲染完才能量。
         现在：表格从第一帧就在（表头立刻可见、列宽有量测对象），空的表体由
         antd 自己的 loading 转圈表达；DataState 只留「失败」与「空态」两档
         —— 它的首屏 loading 档在这个面板里由 `#emptyText` 的分支接管（见下）。
         代价要说清：`:loading="false"` 是**有意**传的，不是漏传 —— DataState
         的 loading 档在这个面板里被替代了，剩下的 `:has-data` 判据仍然成立。 -->
    <DataState
      :error="loadError"
      :has-data="rows.length > 0"
      :loading="false"
      title="请求日志加载失败"
      @retry="load()"
    >
      <!-- 列宽全部由脚本按当前页内容量出来（见 remeasureColumns 与 COL_BOUNDS）：
           每列取「下限」与「本页内容所需宽度」的较大者，上限是软上限 ——
           超出部分交给 ellipsis + 悬停 title。
           下限就是原来那组人工实测的定宽值（实测出处：渠道格 114、
           任务耗时格 104、费用格 82、密钥格 71、状态格 36，2026-09-16 量于
           12px 列表字体），它们同时是「表头文字 + 内边距」的下界，
           所以列再窄也挤不到表头。
           词元那一列 2026-09-16 改成上下两排后重新量过：表头只剩「词元」两个字
           （28px），列宽改由内容决定 —— 12px 字体下最宽的一排是
           「↓ 300.48K ↑ 32.76K」124px（近 7 天输入词元的最大值 304483），
           下排「▣ 479.23K 99.86%」107px。
           操作列 72 -> 64 是「详情」文字链接改成图标按钮那一次（那一列 2026-10-27 已整体移除）
           （现改为点行开详情，见 rowProps）。
           思考等级 2026-09-18 并入模型列（独立 80px 列删除）：胶囊贴在模型名
           后面，「用什么模型、什么强度思考」一行读完。
           2026-09-20 模型列先改成按内容自适应；2026-09-23 推广到每一列
           （站主要求「每列至少把内容显示完整」），scroll.x 改为各列宽之和。
           2026-09-26 第一刀：容器余量原先按比例摊给每一列
           （1920 视口实测 ×1.59），量得再准也被拉伸毁掉 —— 当日改为由
           「密钥」与「操作」之间那列**不绑宽度**的弹性列独吞余量，
           各列按声明宽度 1:1 渲染；渠道下限同日 128 → 88
           （不再按库里最长渠道名拍下限，见 COL_BOUNDS 的注释）。
           2026-09-26 第二刀（当日截图反馈）：1:1 之后 582px 余量全堆在
           密钥与操作之间，一条集中空洞比分散的余量更刺眼 —— 现在改为
           distribute 把余量**等额**摊进每一列（每列 +leftover/10，
           参考站同款日志表就是整表均匀留白），弹性列只剩浮点零头与
           窄窗口时的 0 宽职责（见那列上的注释）。
           横向滚动仍可能发生（内容比容器宽时），固定列的遮挡情况由
           scripts/check-log-columns.mjs 盯着。 -->
      <!-- 外面这层只为扫光存在：亮带是这一层里的绝对定位元素，表格内部
           一个字节都不动（原因见脚本里 fxTargets 的注释 —— 往 tr 里加伪元素会让
           列宽塌回声明宽度）。overflow: hidden 是兜底：亮带永远不该撑出滚动条。
           data-fx 是当前档位：动效层里那几条纯 CSS 的规则靠 .log-table[data-fx='x']
           选中 tr.is-new 的单元格（自上滑入与光晕脉动两档），换档时不用重挂表格。 -->
      <div
        ref="tableWrap"
        class="log-table"
        tabindex="-1"
        :class="{ 'is-compact': logDensity === 'compact' }"
        :data-fx="logFx.fx"
        :data-hint-l="canScrollLeft ? '1' : '0'"
        :data-hint-r="canScrollRight ? '1' : '0'"
      >
        <NewLogEffect :mode="logFx.fx" :targets="fxTargets" />
        <a-table
          :data-source="rows"
          :loading="loading"
          :pagination="pagination"
          :row-class-name="rowClassName"
          :custom-row="rowProps"
          row-key="id"
          size="small"
          :scroll="{ x: columnsTotal, y: TABLE_BODY_Y }"
        >
        <template #emptyText>
          <!-- 首屏加载中不显示空态文案（2026-10-11）：此刻还没有数据，但
               「还没有请求日志」是一个**结论**，而结论要等取数回来才能下。
               原来这条结论由 DataState 的 loading 档挡着（整张表被换成转圈），
               现在表格从第一帧就在，挡住它的责任落到这里：空的表体上方
               只有 antd 自己的 loading 转圈。 -->
          <span v-if="loading" class="loading-quiet" aria-hidden="true"></span>
          <!-- 被排障条件滤空时给一个就地出口：文案说「点上方的条件标签」，
               但标签在屏幕另一端的看板工具栏上 —— 空表这一块自己给按钮更直接
               （EmptyState 的 #action 插槽 2026-10-10 起就支持了，这里补上） -->
          <EmptyState v-else :text="emptyText" size="sm">
            <template v-if="traceId || statusClass" #action>
              <a-button size="small" @click="clearConditions">清除排障条件</a-button>
            </template>
          </EmptyState>
        </template>
        <!-- 请求时间：这一列昨天还占 155px（「2026-09-24 11:01:22」19 个字符），
             是横向滚动的最大单一贡献者，而「今天」这一档下 50 行的日期部分
             逐行完全相同。现在按 fmtTimeCompact 分档显示（今天 = 时分秒），
             完整时间挂在 title 上。省下来的 ~60px 直接来自这一列。 -->
        <a-table-column v-if="colShown.time" title="请求时间" :width="colW.time" fixed="left">
          <template #default="{ record }">
            <span :title="fmtTime(record.created_at)">{{ fmtTimeCompact(record.created_at) }}</span>
          </template>
        </a-table-column>
        <!-- 模型名带 ellipsis：不加的话长模型名会在这里折成两三行，
             把整行从 40px 顶到 98px（50 行就是 5000px 的页面）；
             完整名字悬停可见，详情里也有 -->
        <a-table-column v-if="colShown.model" title="模型" :width="colW.model" ellipsis>
          <template #default="{ record }">
            <!-- 模型、密钥两处用同一个胶囊组件，颜色各自按名字派生
                 （分组色已随分组移除，见文件里 groupStyle 相关说明）。 -->
            <span class="model-cell">
              <GroupTag is-model :name="record.model_requested" />
              <!-- 兜底胶囊：这条请求的模型名没命中白名单，是渠道的默认模型映射
                   接下的（真正发给上游的是 model_upstream）。
                   必须显眼 —— 开了兜底之后客户端写错模型名也不再报错，
                   这个标记是发现「其实没命中」的唯一途径。
                   颜色借用思考档位里最低调的那一档同款（灰），不抢主信息，
                   但形状与位置让它在扫列表时能被一眼扫到。 -->
              <span
                v-if="record.fallback_mapped"
                class="think-pill"
                :style="{ '--pill-color': FALLBACK_COLOR }"
                :title="'模型名没命中白名单，已改用 ' + (record.model_upstream || '默认模型') + ' 请求上游'"
              >兜底</span>
              <!-- 缓存命中胶囊：这条响应来自缓存而不是上游（token 与金额
                   如实为 0，不是漏抓）。与兜底同款形状、借用思考档位里
                   低调的绿色系，扫列表时能认出「这行没花钱」。 -->
              <span
                v-if="record.cache_hit"
                class="think-pill"
                :style="{ '--pill-color': 'var(--text-green)' }"
                :title="'响应来自缓存（不打上游，token 与金额为 0）'"
              >缓存</span>
            </span>
          </template>
        </a-table-column>
        <!-- 思考列（2026-10-27 从模型列的胶囊里拆出来，同日改名并去掉胶囊）。
             拆出来的理由：它此前挤在模型名后面 —— 一个单元格里最多三枚胶囊
             （模型名 + 思考档位 + 兜底），模型列因此被撑到 300px 上限，
             而「这条请求用了什么思考档位」是要横向对比的信息，
             混在模型名里就没法顺着列往下扫。
             没带思考参数的请求显示 -（「没说」不是「off」，见 thinkingTitle） -->
        <a-table-column v-if="colShown.thinking" title="思考" :width="colW.thinking" ellipsis>
          <template #default="{ record }">
            <!-- 纯文字，不再套胶囊（2026-10-27 站主要求）：档位词本身很短，
                 一枚描边胶囊在这里只是多一层框，而颜色只用来区分档位高低 ——
                 同一列里扫的是「有没有 / 是什么档」，默认文字色足够。
                 空值用 - 而不是 —：整表其他格用 —，这一格按站主要求单独用 -。
             ellipsis（2026-10-27 补）：与渠道/客户端列同一处理 —— 没有它时
             列宽差 1px 就会让 "medium" 折成两行（实测踩到），有了它最差也是
             省略号，而档位词很短，正常情况下永远用不到那个省略号。 -->
            <span v-if="record.thinking_level" class="think-level" :title="thinkingTitle(record.thinking_level)">{{ record.thinking_level }}</span>
            <span v-else class="muted" title="请求体里没带思考参数">-</span>
          </template>
        </a-table-column>
        <!-- 渠道列当初是随「按渠道筛选」一起加的，那个筛选现在不再作用于列表；
             这一列留着是因为它本身就回答「这条走的是哪条渠道」——
             排障时正是要看这个，而且一屏里的渠道名往往只差几个字。
             名称前带渠道图标（与渠道页那张表同一个组件、同一套规则）。
             失败请求没走到渠道（channel_id=0）、渠道事后被删都会是空值，显示 — -->
        <a-table-column v-if="colShown.channel" title="渠道" :width="colW.channel" ellipsis>
          <template #default="{ record }">
            <span v-if="record.channel_name" class="chan-cell">
              <ChannelIcon :name="record.channel_name" :icon="channelIconOf(record.channel_id)" :size="18" />
              <!-- 名字带 title：多了图标之后这一格更挤，长渠道名会被省略号
                   截掉，截掉的部分要能悬停看到。
                   内层 .chan-text 是列宽的测量锚点（见 CONTENT_MEASURE）：
                   inline 盒不会被列宽压扁，rect 恒等于文字真实宽度 ——
                   量外层 .chan-name（flex 子项，min-width: 0）量到的是
                   被压缩后的可用宽，长名字永远撑不开列。 -->
              <span class="chan-name" :title="record.channel_key_name ? record.channel_name + ' · 上游密钥：' + record.channel_key_name : record.channel_name">
                <span class="chan-text">{{ record.channel_name }}</span>
              </span>
            </span>
            <span v-else class="muted">—</span>
          </template>
        </a-table-column>
        <!-- 词元那一格：上下两排，上排「输入 / 输出」、下排「缓存 / 命中率」。
             四个数放一格，是因为它们回答的是同一个问题「这次调用用了多少词元」：
             原来是「词元（输入/输出/缓存）」+「缓存命中」两列（合计 260px），
             扫一行要在两处之间来回看。
             箭头朝向按语义定：↑ 是送到模型（输入）、↓ 是模型返回（输出）——
             与参考站截图里「↓ 在前、↑ 在后」的字形顺序是刻意相反的，
             这里以「向上=发给模型、向下=模型发回」这条更好懂的语义为准。
             箭头与缓存盒用内联 SVG 而不是 ↓ ↑ 字符：这两个字形既不是西文也不是
             中文，会落到字体链尾的系统符号字体，线宽与大小随机器变（本项目在字体
             上踩过这个坑，见 ui-spec 第 8 条）；自绘之后三个字形的线宽、圆角、
             跟随字色的方式都是同一套。
             颜色沿用 theme.css 那套语义色（输入陶土 / 输出紫 / 缓存绿），
             命中率与缓存同色 —— 它就是缓存那个数的比值。
             悬停给出一行汇总：图标只表达「这是哪一类词元」，具体数字看悬停。 -->
        <a-table-column v-if="colShown.tokens" title="词元" :width="colW.tokens">
          <template #default="{ record }">
            <div class="token-cell" :title="tokenTitle(record)">
              <div class="tk-line">
                <span class="tk-pair tk-in">
                  <svg class="tk-ico" viewBox="0 0 12 12" aria-hidden="true">
                    <path d="M6 9.8V2.6M2.9 5.4 6 2.3l3.1 3.1" />
                  </svg>
                  <span class="tk">{{ fmtTokens(record.prompt_tokens) }}</span>
                </span>
                <span class="tk-pair tk-out">
                  <svg class="tk-ico" viewBox="0 0 12 12" aria-hidden="true">
                    <path d="M6 2.2V9.4M2.9 6.6 6 9.7l3.1-3.1" />
                  </svg>
                  <span class="tk">{{ fmtTokens(record.completion_tokens) }}</span>
                </span>
              </div>
              <div class="tk-line">
                <span class="tk-pair tk-cache">
                  <svg class="tk-ico" viewBox="0 0 12 12" aria-hidden="true">
                    <rect x="1.6" y="2.4" width="8.8" height="7.2" rx="1.6" />
                    <path d="M3.8 4.9h2.6" />
                  </svg>
                  <span class="tk">{{ fmtTokens(record.cached_tokens) }}</span>
                </span>
                <span class="tk tk-cache tk-rate">{{ cacheRate(record) }}</span>
              </div>
            </div>
          </template>
        </a-table-column>
        <!-- 首字与总耗时合并成一列：它们回答的是同一个问题「这次调用等了多久」。
             分成两列时，扫列表要在两处之间来回看才能拼出一次调用的耗时，
             而这两列加起来 200px 换来的信息量只有两个数。
             单元格里按截图的样式竖排两行（左侧竖条 + 首字 / 耗时）：竖条**断成两段**，
             上段跟首字、下段跟耗时，各自按自己那一行的档位上色 ——
             一整条单色只能表达「这次调用慢」，断成两段才看得出是首字慢还是生成慢。
             标签只留两个字（截图就是这样）：`总耗时` 三个字在 36px 的标签轨里
             会把数值列推远，而这一格的宽度是按最窄列倒推出来的，一寸都不富余。
             数值按同一档位着色，悬停说明这一行是什么、以及这一档的判据。 -->
        <a-table-column v-if="colShown.elapsed"
          title="任务耗时"
          :width="colW.elapsed"
        >
          <template #default="{ record }">
            <div class="dur">
              <!-- 一条竖条、两段。两段各挂自己那一行的档位类，
                   段色由 .dur-bar i 的 currentColor 继承而来 -->
              <span class="dur-bar">
                <i :class="latencyClass(record.first_byte_ms, 'first')" />
                <i :class="latencyClass(record.total_ms, 'total')" />
              </span>
              <div class="dur-line">
                <span class="dur-label">首字</span>
                <span
                  class="dur-value"
                  :class="latencyClass(record.first_byte_ms, 'first')"
                  :title="durTitle('首字', record.first_byte_ms, 'first')"
                >{{ fmtMs(record.first_byte_ms) }}</span>
              </div>
              <div class="dur-line">
                <span class="dur-label">耗时</span>
                <span
                  class="dur-value"
                  :class="latencyClass(record.total_ms, 'total')"
                  :title="durTitle('耗时', record.total_ms, 'total')"
                >{{ fmtMs(record.total_ms) }}</span>
              </div>
            </div>
          </template>
        </a-table-column>
        <a-table-column v-if="colShown.cost"
          title="费用"
          :width="colW.cost"
        >
          <template #default="{ record }">
            <!-- 包一层 .txt-cell：它是这一列的测量锚点（见 CONTENT_MEASURE）。
                 必须是普通 inline —— inline-block 会改变单元格行高
                 （ui-spec 第 10 条实测 41px → 49px），而 inline 盒子的
                 rect 宽度恰好就是文本自身的宽度。 -->
            <span class="txt-cell tabular-nums" :class="{ 'is-unpriced': isUnpricedPricing(record.pricing_snapshot) }"><template v-if="splitCostParts(logCost(record)).tail">{{ splitCostParts(logCost(record)).head }}<span class="num-tail">{{ splitCostParts(logCost(record)).tail }}</span></template><template v-else>{{ logCost(record) }}</template></span>
          </template>
        </a-table-column>
        <!-- 速度列：每秒词元输出速度。只有一个含义 —— 输出词元 ÷ 首字后生成时段
             （口径与六种「量不到」的判据见 components/speed.ts）。量不到的行显示 —，
             悬停说明讲清是哪种量不到（上游一次发出 / 窗口只有几毫秒 / 算出来超过
             物理上限 / 非流式 / 没有输出词元 / 没量到耗时）—— 不换分母凑数：
             总耗时口径含排队与首字等待，与生成速度不是一回事。
             流式且量得到的行在数值前带「流」胶囊（同一行）—— 输出速度要结合输出
             方式才读得懂。失败请求通常没有输出词元，显示 — -->
        <a-table-column v-if="colShown.speed" title="速度" :width="colW.speed">
          <template #default="{ record }">
            <!-- 正常流式计算出了速度（维持现有这套不变） -->
            <span v-if="tokPerSec(record)" class="spd-cell" :title="speedTitle(record)">
              <span v-if="record.stream" class="stream-pill" :class="{ 'is-fast': (record.output_tokens || 0) > 80 }">流</span>
              <span class="spd">{{ tokPerSec(record) }} t/s</span>
            </span>
            <!-- 上游一次性整包返回 token：显示灰色胶囊「流」+ 输出 token 数（如 81tok） -->
            <span v-else-if="isOneShotStream(record)" class="spd-cell is-oneshot" :title="speedTitle(record)">
              <span class="stream-pill is-muted">流</span>
              <span class="spd">{{ record.completion_tokens }}tok</span>
            </span>
            <span v-else class="muted" :title="speedTitle(record)">—</span>
          </template>
        </a-table-column>
        <!-- 状态列移到费用之后（站主 2026-09-20 要求）：数字区（词元/耗时/费用）
             读完后，「成没成」与「哪把密钥」两个结果性信息收尾 -->
        <a-table-column v-if="colShown.status"
          title="状态"
          :width="colW.status"
        >
          <template #default="{ record }">
            <!-- 状态徽标与光谱脉冲标尺（方案 6） -->
            <span
              class="status-pill"
              :class="['is-' + statusColor(record.status_code), { 'is-429': record.status_code === 429, 'is-504': record.status_code === 504 }]"
              :title="statusTitle(record.status_code)"
            >
              <i class="dot" aria-hidden="true" />
              <span v-if="record.status_code === 429" class="status-spec-icon" aria-hidden="true">⏳</span>
              <span v-else-if="record.status_code === 504" class="status-spec-icon" aria-hidden="true">⚡</span>
              {{ record.status_code }}
            </span>
          </template>
        </a-table-column>
        <!-- 密钥跟着状态收尾：它们本来就是一问一答（哪把密钥、结果如何） -->
        <a-table-column v-if="colShown.key" title="密钥" :width="colW.key" ellipsis>
          <template #default="{ record }">
            <GroupTag
              v-if="record.api_key_name"
              class="key-tag"
              :name="record.api_key_name"
            />
            <span v-else class="muted">—</span>
          </template>
        </a-table-column>
        <!-- 客户端（2026-10-14 加）：这条请求是谁发来的。图标 + 识别出的短名
             （识别规则见 relay.ExtractClient 的规则表；图标见 clientMeta.ts）。
             空值有两种来源、显示同一种 —：请求根本没带 UA，或加列之前的历史行
             （与 client_ip 同一种空值语义 —— 都是「当时没记」）。
             内层 .cli-text 是列宽的测量锚点（见 CONTENT_MEASURE）：与渠道列
             .chan-text 同构 —— 外层 .cli-name 是 flex 子项（min-width: 0）
             会被列宽压扁，量它等于量「当前列宽」，长名字永远撑不开列；
             inline 盒不被压缩，rect 恒等于文字真实宽度。 -->
        <a-table-column v-if="colShown.client" title="客户端" :width="colW.client" ellipsis>
          <template #default="{ record }">
            <span v-if="record.client_name" class="cli-cell">
              <ClientIcon :spec="clientIcon(record)" :size="18" />
              <!-- 名字带 title：识别不出的长 product token 会被省略号截掉，
                   截掉的部分要能悬停看到；title 顺带给出来源 UA，
                   识别依据在列表里就能核对，不必开详情 -->
              <span class="cli-name" :title="clientTitle(record)">
                <span class="cli-text">{{ clientLabel(record) }}</span>
              </span>
            </span>
            <span v-else class="muted">—</span>
          </template>
        </a-table-column>
        <!-- 弹性列（2026-09-26 加，**有意**不绑 width）。它经历两轮分工：
             上午：容器比十列的声明合计宽时，Chrome 的 fixed 表格布局会把余量
             按比例摊给所有绑了宽度的列（1920 实测 ×1.59），这列不绑宽度就能
             独吞全部余量，其余十列按声明宽 1:1 渲染 —— 修掉了「每列凭空
             多一截空白」。
             下午（当日截图反馈）：582px 余量独吞成一整条，密钥与操作之间
             空出一道刺眼的洞。余量改由 distribute 等额摊进每一列（见脚本），
             这列退到只剩两份职责：吸收均摊后的浮点零头（亚像素，0.0xpx），
             以及窄窗口（声明合计比容器宽、表格横向滚动）时自己收到 0px ——
             customHeaderCell/customCell 把内边距清零，保证这道缝不留痕迹。
             名字里没有"列"的语义，它就是一行行进来的空白。 -->
        <a-table-column
          title=""
          :custom-header-cell="elasticCell"
          :custom-cell="elasticCell"
        />
        <!-- 操作列已于 2026-10-27 移除（站主要求）：打开详情的入口改为
             直接点行（见 rowProps 的 onClick）。行本身从 2026-10-11 起就是
             这张表的键盘入口（roving tabindex + 回车），鼠标原先是唯一的
             「必须瞄准一个 28px 按钮」的动作 —— 现在两者统一到行上。
             缓存好处的顺带一条：省下 64px 宽度，窄屏能多留一列。 -->
        </a-table>
      </div>

      <!-- 日志队列水位条 2026-09-26 应站主要求移除（不再常驻显示「日志队列」标签）。
           队列满导致丢统计时仍会弹一次性 error 提示（见 onLive('health')），
           只是界面上不再有常驻水位。 -->
    </DataState>

    <!-- :open + @close 而不是 v-model:open：关抽屉要顺手把 URL 里的 ?log= 清掉
           （见 closeDetail），双向绑定没法插这一步 -->
    <a-drawer :open="detailOpen" :title="detailTitle" :width="modalWidth(720)" @close="closeDetail">
      <!-- 上一条 / 下一条：排障的常态是连着看几条，而原来只能关掉、回列表、
           再找下一行 —— 每看一条都要重新定位一次。按钮与 ↑ / ↓ 是同一件事，
           键盘用户不必先 Tab 到按钮上（见 onDetailKeydown）。 -->
      <template #extra>
        <a-space>
          <!-- 复制 cURL 的入口只在下面的「终端复现」框里保留一份
               （2026-11-05 站主要求移除这里重复的按钮）。 -->
          <a-button
            size="small"
            :disabled="detailIndex <= 0"
            aria-label="上一条记录"
            @click="goDetail(-1)"
          >
            上一条
          </a-button>
          <a-button
            size="small"
            :disabled="detailIndex < 0 || detailIndex >= rows.length - 1"
            aria-label="下一条记录"
            @click="goDetail(1)"
          >
            下一条
          </a-button>
        </a-space>
      </template>
      <a-descriptions v-if="current" :column="1" bordered size="small">
        <a-descriptions-item label="Trace ID">
          {{ current.trace_id }}
          <a-button type="link" size="small" class="trace-link" @click="copyTraceId">
            <CheckOutlined v-if="copiedWhat === 'trace'" class="trace-copy-ok" />
            <CopyOutlined v-else />
            {{ copiedWhat === 'trace' ? '已复制' : '复制' }}
          </a-button>
          <a-button type="link" size="small" class="trace-link" @click="onlyThisTrace">
            只看这条链路
          </a-button>
        </a-descriptions-item>
        <a-descriptions-item label="请求模型">
          <GroupTag is-model :name="current.model_requested" />
        </a-descriptions-item>
        <a-descriptions-item label="上游模型">
          <GroupTag is-model v-if="current.model_upstream" :name="current.model_upstream" />
          <template v-else>-</template>
          <!-- 上游模型也要复制：它是要贴进上游控制台、用量页面或工单的那个名字，
               与「请求模型」常常不是同一个（兜底映射时差得更远） -->
          <a-button
            v-if="current.model_upstream"
            type="text"
            size="small"
            class="table-icon-btn desc-copy"
            :aria-label="'复制上游模型名 ' + current.model_upstream"
            @click="copyField(current.model_upstream, 'upstream')"
          >
            <CheckOutlined v-if="copiedWhat === 'field:upstream'" class="trace-copy-ok" />
            <CopyOutlined v-else />
          </a-button>
          <!-- 两个模型名不一样时必须解释「为什么」，否则看着像串了数据。
               兜底是其中最常见的原因：客户端请求的模型名没命中白名单，
               渠道用它的默认模型接单（见渠道管理的「默认模型映射」）。
               另一处提示放在这里而不是单独列一项：它修饰的正是上面这个
               「上游模型」值，分开写会让人以为是两件无关的事 -->
          <div v-if="current.fallback_mapped" class="fallback-note">
            模型名没命中白名单，经渠道的「默认模型映射」改用
            {{ current.model_upstream || '默认模型' }} 请求上游；费用按它的单价计算
          </div>
        </a-descriptions-item>
        <a-descriptions-item label="思考等级">
          <span v-if="current.thinking_level" class="think-pill" :style="{ '--pill-color': thinkingColor(current.thinking_level) }">{{ current.thinking_level }}</span>
          <template v-else>-</template>
        </a-descriptions-item>
        <a-descriptions-item v-if="current.cache_hit" label="响应来源">
          <span class="think-pill" :style="{ '--pill-color': 'var(--text-green)' }">缓存命中</span>
          <span style="margin-left: 6px; color: var(--color-text-secondary)">未打上游，token 与金额为 0 是缓存给的</span>
        </a-descriptions-item>
        <a-descriptions-item label="协议链路">
          <div class="proto-flow">
            <span class="proto-badge in">{{ currentProtocolFlow.inbound }}</span>
            <span class="proto-arrow">➔</span>
            <span class="proto-badge up">{{ currentProtocolFlow.upstream }}</span>
            <span class="proto-tag" :class="currentProtocolFlow.tone" :title="currentProtocolFlow.title">
              {{ currentProtocolFlow.label }}
            </span>
          </div>
        </a-descriptions-item>
        <a-descriptions-item label="流式">{{ current.stream ? '是' : '否' }}</a-descriptions-item>
        <a-descriptions-item label="词元明细">
          输入 {{ fmtTokens(current.prompt_tokens) }} · 输出 {{ fmtTokens(current.completion_tokens) }} ·
          缓存命中 {{ fmtTokens(current.cached_tokens) }} · 缓存写入 {{ fmtTokens(current.cache_creation_tokens) }} ·
          推理 {{ fmtTokens(current.reasoning_tokens) }} · 命中率 {{ cacheRate(current) }}
        </a-descriptions-item>
        <a-descriptions-item label="重试">
          {{ current.retry_count > 0 ? '重试 ' + current.retry_count + ' 次' : '无' }}
        </a-descriptions-item>
        <!-- 故障转移链路：每次失败尝试的渠道、状态码与用量。
             失败尝试的 token 上游可能照收（context-length-exceeded 的 400 就是
             典型），但主词元只记最终那次成功/最终应答 —— 账面对不上上游账单
             时先看这里，差额多半是这些失败尝试的消耗 -->
        <a-descriptions-item v-if="(current.retry_trail?.steps?.length || 0) > 0" label="失败链路">
          <div class="trail-list">
            <div v-for="(s, i) in current.retry_trail!.steps" :key="i" class="trail-row">
              <span class="trail-idx">{{ i + 1 }}</span>
              <span class="trail-ch">{{ s.channel_name || '#' + s.channel_id }}</span>
              <span v-if="s.channel_key_id" :title="'上游密钥 #' + s.channel_key_id">{{ s.channel_key_name || '密钥 #' + s.channel_key_id }}</span>
              <span v-if="s.upstream_protocol" class="trail-proto" title="该次失败尝试的上游出站协议">{{ s.upstream_protocol }}</span>
              <span v-if="s.status_code" class="trail-code">{{ s.status_code }}</span>
              <span class="trail-err" :title="s.error">{{ s.error }}</span>
              <span v-if="s.usage && s.usage.total_tokens" class="trail-tokens">
                损耗 {{ fmtTokens(s.usage.total_tokens) }} tokens
              </span>
              <!-- 换渠道前的等待：只有「下一个候选打在同一台上游」才会有。
                   显示出来是为了让「有没有对同一上游连打」这件事可查 ——
                   那正是上游会判我们攻击的形态 -->
              <span v-if="s.wait_before_ms" class="trail-wait" title="重试前等待，避免连续请求同一上游">
                等 {{ s.wait_before_ms }}ms 后重试
              </span>
            </div>
          </div>
        </a-descriptions-item>
        <a-descriptions-item label="耗时">
          首字 {{ fmtMs(current.first_byte_ms) }} · 上游握手 {{ fmtMs(current.upstream_ms) }} ·
          总共 {{ fmtMs(current.total_ms) }}
          <!-- 速度口径与列表一致（见 tokPerSec）：量不到生成时段就显示 —，
               悬停说明讲原因 —— 与列表同款处理，不在这里悄悄少一段 -->
          <span> · 速度 <span :title="speedTitle(current)"><template v-if="tokPerSec(current)">{{ tokPerSec(current) }} t/s</template><template v-else-if="isOneShotStream(current)">{{ current.completion_tokens }}tok（一次性返回）</template><template v-else>—</template></span></span>
          <!-- 时序瀑布：条长 = 该阶段占总耗时的比例，条色沿用耗时分级 -->
          <div v-if="waterfallRows.length" class="wf">
            <div v-for="r in waterfallRows" :key="r.label" class="wf-row">
              <span class="wf-label">{{ r.label }}</span>
              <span class="wf-track">
                <i class="wf-bar" :class="r.cls" :style="{ width: r.pct + '%' }" />
              </span>
              <span class="wf-val">{{ r.text }}</span>
            </div>
            <!-- 自适应时间刻度标尺 -->
            <div v-if="current.total_ms && waterfallTicks.length" class="wf-ruler" aria-hidden="true">
              <span class="wf-label" />
              <div class="wf-ruler-track">
                <span
                  v-for="tick in waterfallTicks"
                  :key="tick.ratio"
                  class="wf-tick"
                  :style="{ left: tick.ratio * 100 + '%' }"
                >
                  <i class="wf-tick-mark" />
                  <span class="wf-tick-text">{{ tick.label }}</span>
                </span>
              </div>
              <span class="wf-val" />
            </div>
          </div>
        </a-descriptions-item>
        <a-descriptions-item label="费用">
          <!-- 与列表同一个规则（utils/money.ts 的 costText）。
               这里原来是 toFixed(8)：同一个数字，列表显示 ¥0.037510、
               详情显示 ¥0.03751000 —— 多出来的两位既不是精度也不是信息 -->
          <span v-if="isUnpricedPricing(current.pricing_snapshot)" class="unpriced-cost" title="该模型未匹配内置价格目录，本次费用未计算">未定价</span>
          <template v-else>{{ logCostText(current) }}</template>
          <!-- 金额为什么是这个数：把当时生效的倍率与来源摊开，省得去猜 -->
          <a-tag v-if="costMultiplierTag(current).peak" color="orange" style="margin-left: 6px">
            {{ costMultiplierTag(current).peak }}
          </a-tag>
          <a-tag v-else-if="costMultiplierTag(current).fixed" style="margin-left: 6px">
            {{ costMultiplierTag(current).fixed }}
          </a-tag>
        </a-descriptions-item>
        <a-descriptions-item v-if="multiplierSourceText(current)" label="计价">
          {{ multiplierSourceText(current) }}
        </a-descriptions-item>
        <!-- 四个「拿去别处查」的字段各配一个图标复制按钮（2026-10-11）：
             渠道名 → 渠道页、密钥名 → 密钥页、上游模型 → 上游控制台/工单、
             客户端 IP → 访问日志/防火墙。图标按钮与列表操作列同款，
             不占宽度；aria-label 是它唯一的可访问名（读屏用户听不到「按钮」）。 -->
        <a-descriptions-item v-if="current.channel_name" label="渠道">
          {{ current.channel_name }}
          <a-button
            type="text"
            size="small"
            class="table-icon-btn desc-copy"
            :aria-label="'复制渠道名 ' + current.channel_name"
            @click="copyField(current.channel_name, 'channel')"
          >
            <CheckOutlined v-if="copiedWhat === 'field:channel'" class="trace-copy-ok" />
            <CopyOutlined v-else />
          </a-button>
        </a-descriptions-item>
        <a-descriptions-item v-if="current.channel_key_id || current.channel_key_name" label="上游密钥">
          <span :title="'上游凭据 ID：' + current.channel_key_id">
            {{ current.channel_key_name || ('密钥 #' + current.channel_key_id) }}
          </span>
        </a-descriptions-item>
        <a-descriptions-item v-if="current.api_key_name" label="密钥">
          {{ current.api_key_name }}
          <a-button
            type="text"
            size="small"
            class="table-icon-btn desc-copy"
            :aria-label="'复制密钥名 ' + current.api_key_name"
            @click="copyField(current.api_key_name, 'key')"
          >
            <CheckOutlined v-if="copiedWhat === 'field:key'" class="trace-copy-ok" />
            <CopyOutlined v-else />
          </a-button>
        </a-descriptions-item>
        <!-- 客户端（2026-10-14）：识别出的名字 + 原始 UA 原文。
             UA 只在详情里出现（列表列只放短名 —— 它长且噪声大），但它是
             「规则为什么没认出这个客户端」的唯一证据：探出新客户端后
             照着它补 relay/client.go 的规则表，这是识别能持续变准的闭环。
             复制按钮给的是原始 UA（要贴进工单与规则表的是它，不是名字）。
             与上面三项不同，这一项不套用 copyField 的 label 文案 ——
             客户端的真相在 UA 里，复制它比复制显示名有用。 -->
        <a-descriptions-item v-if="current.client_name || current.client_ua" label="客户端">
          <span v-if="current.client_name">{{ clientLabel(current) }}</span>
          <span v-else class="muted">未识别</span>
          <a-button
            v-if="current.client_ua"
            type="text"
            size="small"
            class="table-icon-btn desc-copy"
            :aria-label="'复制客户端 User-Agent ' + current.client_ua"
            @click="copyField(current.client_ua, 'ua')"
          >
            <CheckOutlined v-if="copiedWhat === 'field:ua'" class="trace-copy-ok" />
            <CopyOutlined v-else />
          </a-button>
          <!-- UA 原文用等宽小字单独一段：它经常很长（含括号与分号），
               与名字挤在一行会把名字冲掉；强制断行避免把抽屉撑出横向滚动 -->
          <div v-if="current.client_ua" class="ua-text">{{ current.client_ua }}</div>
        </a-descriptions-item>
        <a-descriptions-item v-if="current.client_ip" label="客户端 IP">
          {{ current.client_ip }}
          <a-button
            type="text"
            size="small"
            class="table-icon-btn desc-copy"
            :aria-label="'复制客户端 IP ' + current.client_ip"
            @click="copyField(current.client_ip, 'ip')"
          >
            <CheckOutlined v-if="copiedWhat === 'field:ip'" class="trace-copy-ok" />
            <CopyOutlined v-else />
          </a-button>
        </a-descriptions-item>
        <a-descriptions-item v-if="current.error" label="错误">
          <div class="err-head">
            <span class="err-head-text">上游返回的原始错误</span>
            <a-button type="link" size="small" class="trace-link" @click="copyError">
              <CheckOutlined v-if="copiedWhat === 'err'" class="trace-copy-ok" />
              <CopyOutlined v-else />
              {{ copiedWhat === 'err' ? '已复制' : '复制' }}
            </a-button>
          </div>
          <pre class="err-box">{{ current.error }}</pre>
        </a-descriptions-item>
        <a-descriptions-item label="终端复现">
          <div class="terminal-box">
            <div class="terminal-bar">
              <span class="term-dots" aria-hidden="true">
                <i class="dot-red" /><i class="dot-yellow" /><i class="dot-green" />
              </span>
              <span class="term-title">cURL Instant Reproduction</span>
              <a-button type="text" size="small" class="term-copy" @click="copyCurl">
                <CheckOutlined v-if="copiedWhat === 'curl'" class="trace-copy-ok" />
                <CopyOutlined v-else />
                <span>{{ copiedWhat === 'curl' ? '已复制' : '复制' }}</span>
              </a-button>
            </div>
            <pre class="terminal-code"><code>{{ terminalCurlSnippet }}</code></pre>
          </div>
        </a-descriptions-item>
      </a-descriptions>

    </a-drawer>
  </PanelCard>
</template>

<style scoped>
/* 「词元」那一格：上下两排、小一档字，上排输入/输出、下排缓存/命中率。
   两排 15px 合计 30px，再用 -4px 的上下负边距挤成 22px —— 与「任务耗时」列
   同一手法，行高因此与改版前完全一样（实测 44/45px 两档）。
   行高一变，固定表体的可视行数与滚动位置都会跟着变（见 TABLE_BODY_Y 的说明）。

   ---- 2026-09-24 改版：两排共用一个网格，数字按列右对齐 ----
   改版前每一排是各自独立的 flex，四个数左对齐，于是「↓」的位置跟着「↑」的
   位数左右跑（`↑ 1.33K ↓ 3.66K` 与 `↑ 139 ↓ 42` 的 ↓ 差约 20px）——
   竖着扫这一列时找不到基准。现在两排合成一个 grid，四个格子按列对齐：
     第 1 列 = 输入 / 缓存命中   第 2 列 = 输出 / 命中率
   两排共用同一组轨道（这是关键：改版前是「每排一个网格」，
   auto 轨道跟着各排内容伸缩，整块宽度与左缘因此逐行漂移，
   实测 50 行里 5～6 个位置、左右漂 9.38px）。同一组轨道下，
   右对齐的数字右缘在整列里落在同一条竖线上。

   必须是「块级 + 定宽 = 内容宽」而不是撑满单元格：全局规则里单元格是
   text-align: center（theme.css），撑满的块级盒子会让两排从左起排
   （实测右空隙比左空隙大 42px），而这个盒子同时是**列宽的测量锚点**
   （见 CONTENT_MEASURE），撑满时 scrollWidth 量到的是单元格宽度而不是内容，
   列宽就再也不随内容变了 —— 这正是「费用列锚点失效」的同一个坑。
   width: fit-content 两头都顾上：盒子贴着内容，margin-inline auto 负责居中，
   锚点量到的也就是内容本身。

   ---- 轨道 min 的取法（这里错过一次，记下来）----
   第一版写 minmax(58px, auto) / minmax(52px, auto)，是从「最窄窗口的可用宽度」
   倒推的。结果：**同一列里不同行的右缘仍差 2.78px** —— 因为轨道是每行各自
   计算的，内容不满 58px 的行轨道就是 58，内容 63.56px 的行轨道是 63.56，
   而整块又居中，于是右缘跟着走。
   正确取法是「按真实内容的实测最大值」：把库里所有行的四个槽位逐一量出来
   （见审评取证的 measure-tk.js），得
     第 1 列 max(输入 63.56, 缓存 63.56) = 63.56
     第 2 列 max(输出 49.16, 命中率 40.81) = 49.16
   min 取 66 / 54（留一点余量），两列合计 66 + 8 + 54 = **128px** ——
   与改版前那条单轨道的定宽正好相等，所以列宽行为与之前完全一致，
   只是从「一根轨道」变成「两根对齐的轨道」。
   min 一旦覆盖了真实最大值，auto 就永远不会被触发，
   所有行的轨道因而恒等 —— 这才是右缘能对齐的原因。

   万一真出现八位词元（fmtTokens 写成 1234.56K，约 88px），
   minmax 的 auto 会让那一行的第 1 列让开，不会把数字压到相邻格上 ——
   代价只是那一行的右缘偏一点，而这种事在 25152 行里没有发生过。 */
.token-cell {
  display: grid;
  grid-template-columns: minmax(66px, auto) minmax(54px, auto);
  justify-content: center;
  column-gap: 8px;
  width: fit-content;
  margin: -4px 0;
  margin-inline: auto;
  white-space: nowrap;
  font-size: var(--font-size-sm);
  line-height: 15px;
  font-variant-numeric: tabular-nums;
}
/* display: contents 让两排的四个格子直接成为上面那个网格的子项 ——
   两排因此共用同一组轨道。颜色仍然按 DOM 继承，不受影响 */
.tk-line { display: contents; }
/* 图标与它后面那个数是「一组」：组内 4px。
   整组靠右（justify-self: end）：数字的右缘因此对齐，
   图标会随之左右移动 —— 但图标只是个字形，数字对齐才是扫列时要的。
   两个组之间靠网格的 column-gap 拉开。 */
.tk-pair {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  justify-self: end;
}
/* 命中率与缓存那个数配对，落在第 2 列、右对齐 */
.tk-rate { justify-self: end; }
/* 三个字形（下箭头 / 上箭头 / 缓存盒）共用一条描边规则：
   线宽、圆角、颜色来源都一致，换字形时不必逐个调。
   颜色走 currentColor —— 挂色的地方是外面那一组（.tk-in/.tk-out/.tk-cache），
   图标与数字因此必然同色，不会出现「图标忘了上色」 */
.tk-ico {
  width: 12px;
  height: 12px;
  flex: none;
  fill: none;
  stroke: currentColor;
  stroke-width: 1.5;
  stroke-linecap: round;
  stroke-linejoin: round;
}
/* 详情里的「只看这条链路」：贴着 trace_id 放，弱化成次要操作，
   别让人以为它是个必须点的按钮 */
.trace-link { margin-left: 8px; font-size: var(--font-size-sm); }
/* 复制成功时按钮内图标变形为绿色对勾（与密钥页同一套观感，见 useCopyFeedback；
   copy-pop 的 keyframes 在 theme.css 全局层，与密钥页共用同一个） */
.trace-copy-ok {
  color: var(--text-green);
  animation: copy-pop 0.22s cubic-bezier(0.2, 0, 0, 1);
}

/* ---- 详情抽屉的耗时瀑布（2026-09-27）----
   三行水平条：标签 / 轨道 / 数值。轨道底用次要色 12% 的浅槽，
   条色取该阶段的耗时分级色（与列表里同一个 lat-* 类，currentColor 上色）。
   grid 定宽三轨：标签与数值不随条长漂移，上下三行严格对齐才读得出比例。 */
.wf {
  display: flex;
  flex-direction: column;
  gap: 3px;
  width: 100%;
  margin-top: 8px;
}
.wf-row {
  display: grid;
  grid-template-columns: 64px minmax(0, 1fr) 72px;
  gap: 8px;
  align-items: center;
  font-size: var(--font-size-sm);
  line-height: 16px;
}
.wf-label {
  color: var(--color-text-secondary);
  white-space: nowrap;
}
.wf-track {
  position: relative;
  height: 6px;
  border-radius: 3px;
  /* 浅槽：让「条长」有分母可读 —— 没有槽，半长与全长没有区别 */
  background: color-mix(in oklab, var(--color-text-secondary) 12%, transparent);
  overflow: hidden;
}
.wf-bar {
  position: absolute;
  top: 0;
  bottom: 0;
  left: 0;
  border-radius: 3px;
  background: currentColor;
  box-shadow: 0 0 6px color-mix(in oklab, currentColor 55%, transparent);
  /* 条长变化时的过渡：翻到上一条/下一条日志时比例条平滑重排 */
  transition: width 0.3s var(--ease-expo);
}
.wf-val {
  text-align: right;
  font-variant-numeric: tabular-nums;
  color: var(--color-text);
  white-space: nowrap;
}
.wf-ruler {
  display: grid;
  grid-template-columns: 64px minmax(0, 1fr) 72px;
  gap: 8px;
  align-items: center;
  margin-top: 2px;
}
.wf-ruler-track {
  position: relative;
  height: 14px;
}
.wf-tick {
  position: absolute;
  top: 0;
  transform: translateX(-50%);
  display: flex;
  flex-direction: column;
  align-items: center;
}
.wf-tick:first-child {
  transform: translateX(0);
  align-items: flex-start;
}
.wf-tick:last-child {
  transform: translateX(-100%);
  align-items: flex-end;
}
.wf-tick-mark {
  width: 1px;
  height: 3px;
  background: var(--color-border);
}
.wf-tick-text {
  font-size: var(--font-size-2xs);
  color: var(--color-text-tertiary);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}

/* 错误区的小标题行：说明 + 复制按钮。报障场景下这行字能省掉
   「这一坨是什么」的疑问，复制按钮则免去长报文的划选 */
.err-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--gap);
  margin-bottom: 4px;
}
.err-head-text {
  font-size: var(--font-size-sm);
  color: var(--color-text-secondary);
}

/* 模型、密钥两列各是一个胶囊，用的是同一个组件（components/GroupTag.vue），
   颜色各自按名字派生（utils/groupStyle 的回落路径）。
   分组已随 2026-10-26 的重构移除：原来「同一行三枚胶囊共用分组色」的规则
   没有了依附对象，名字派色让跨行扫读时同一模型 / 同一把密钥颜色稳定。
   颜色不是唯一线索：两列里都写着名字。 */
/* 词元三段各自的颜色（变量定义见 theme.css，深色主题自动换档）。
   挂在「图标 + 数值」这一组上：图标靠 currentColor 继承，数字直接继承，
   一组两处必然同色 */
.tk-in { color: var(--token-input); }
.tk-out { color: var(--token-output); }
.tk-cache { color: var(--token-cache); }

/* 耗时分级：文字色。竖条（.dur-bar）的段色继承同一个 currentColor，
   所以文字与竖条永远不会对不上 */
.lat-fast { color: var(--latency-fast); }
.lat-mid { color: var(--latency-mid); }
.lat-slow { color: var(--latency-slow); font-weight: 500; }
.lat-none { color: var(--color-text-secondary); }

/* 「任务耗时」列：两行数值共用左侧一条竖条。
   竖条**不再固定是绿色**，按截图断成两段：上段跟「首字」、下段跟「耗时」，
   段色各自继承该行数值的 currentColor。一整条单色只能表达「这次调用慢」，
   断成两段才看得出是首字慢还是生成慢。
   数值是正文，走上面那一组 --text-* 分级色（对比度依据见 theme.css）。

   字体比正文小一档、行高压到 15px：两行合计 30px，只比一行正文（22px）高一点。
   再用 -4px 的上下负边距把这两行挤进单元格的 8px 内边距里，
   行高因此与合并前完全一样（实测都是 40.6px，没有被这两行顶高）——
   行高一变，固定表体的可视行数与滚动位置都会跟着变（见 TABLE_BODY_Y 的说明）。

   justify-content: center 而不是 inline-grid：单元格是 text-align: center
   （theme.css 的全局规则），块级 grid 会撑满单元格、内容从左边起排，看着就是
   「这一列没居中」（实测右空隙比左空隙大 27px）；而 inline-grid 会参与行盒，
   把行高从 41px 顶到 49px。块级 grid 居中轨道，行高与居中同时保住。

   **第二列必须是固定宽度，不能是 auto**：auto 轨道跟着数值长短伸缩
   （实测 45.7px「-」→ 87.05px「466.50s」），整块宽度随之变化，而它又是居中的
   —— 于是每行的竖条落在不同的 x 上（实测 50 行里有 1029.42 / 1033.02 /
   1036.63 三个位置，左右漂 7.2px）。站主的原话是「强迫症受不了」。
   定宽之后整块宽度恒定，竖条每行都在同一条竖直线上，整体依旧是居中的。

   94px 是按「列最窄时的可用宽度」倒推的：窗口窄到出现横向滚动时，这一列回到
   声明的 120px，减去左右各 8px 内边距只剩 104px —— 整块 = 3px 竖条 + 6px 间隔
   + 文本轨道，所以文本轨道最多 95px。取 94px 留 1px 余量，装得下库里真实最长值
   466.50s（标签 36 + 组内 gap 6 + 数值 45.05 = 87.05px）。
   真出现四位秒数（1234.57s，需 94.25px）时轨道按 minmax 让开几像素，
   超出单元格的部分按原来的约定溢出，不改变行高（见 .dur-line 的说明）。 */
.dur {
  display: grid;
  justify-content: center;
  /* 3px 竖条 + 6px 间隔 + ≥94px 文本轨道：正常数据下整块恒定 103px，
     最窄窗口（可用 104px）里也不会顶破单元格 */
  grid-template-columns: 3px minmax(94px, auto);
  column-gap: 6px;
  align-items: center;
  margin: -4px 0;
  font-size: var(--font-size-sm);
  line-height: 15px;
  font-variant-numeric: tabular-nums;
}
/* 竖条本身也是一个两行的 grid，两段各占一行 —— 分段因此天然与两行文字齐平，
   不用写死像素高度（字号或行高改了，两段跟着走）。

   ---- 2026-09-24 改版：两段由「连成一整条」改成「两枚独立的短标」----
   改版前是 grid-template-rows: 1fr 1fr + 整条 border-radius + overflow: hidden：
   两段等高、紧贴、共用一个圆角外壳 —— 视觉上就是一根**被分成两截的比例条**。
   但它不是比例条：段高恒为 1fr，与首字/耗时的数值大小毫无关系，
   它表达的只是「这两行各自属于哪个耗时档位」。
   实测代价：站主与审评者都把它读成了「首字占这次调用的比例」，
   而 3px 宽的色块本来也分辨不出档位色（橙 #a16207 与红 #c0392b 在 3px 上
   几乎一样）。**画成比例条就得是比例条** —— 要么改成真比例，要么别像比例条。
   选了后者：两段各留 3px 高、分开成两枚圆角短标，与右侧两行文字一一对位，
   读法变成「上面那行的档位色 / 下面那行的档位色」，不再暗示比例。
   段色仍然继承各自那一行的 currentColor，与数值色同源。 */
.dur-bar {
  grid-column: 1;
  grid-row: 1 / span 2;
  display: grid;
  grid-template-rows: 1fr 1fr;
  align-self: stretch;
  /* 两段之间的缝：没有它两枚短标又会连成一条 */
  row-gap: 3px;
  padding: 1px 0;
}
/* 两段各自继承自己那一行的 currentColor：段色与数值色永远同源，
   不会出现「文字橙、竖条绿」这种对不上的情况 */
.dur-bar i {
  background: currentColor;
  border-radius: 2px;
  box-shadow: 0 0 4px currentColor;
}
.dur-line {
  grid-column: 2;
  display: flex;
  gap: 6px;
  /* 两行是这个单元格的全部：数值再长也不许折到第三行 ——
     折了行高就从 39px 涨上去，整张表的可视行数与滚动位置都会变。
     极端长的耗时（如 36000.00s，10 小时）宁可溢出到相邻单元格的内边距上，
     也不改变行高。实测库里最大值是 466.50s，离列宽还差得远。 */
  white-space: nowrap;
}
/* 标签固定宽度：两行的数值因此从同一个位置起排，扫一列数时不会左右跳。
   两行都只用两个字（截图就是这样）：三个字的「总耗时」会把数值列推远，
   而这一格的宽度是按最窄列倒推的，一寸都不富余 */
.dur-label {
  flex: none;
  width: 36px;
  color: var(--color-text-secondary);
}

/* 渠道那一格：图标 + 名字。
   与「词元」「任务耗时」同理用 justify-content: center 居中：单元格是
   text-align: center，而块级 flex 会撑满单元格、图标从最左边起排
   （实测右空隙比左空隙大 14px）。名字比列宽长时，chan-name 自己会被压缩
   （min-width: 0 + overflow: hidden），所以这里的居中不会把内容顶出去。
   chan-name 要 min-width: 0 + 省略号：flex 子项默认不肯缩到内容宽度以下，
   长渠道名会顶破单元格，而不是像其它列那样出现「…」。 */
.chan-cell { display: flex; justify-content: center; align-items: center; gap: 6px; min-width: 0; }
.chan-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

/* 客户端格（2026-10-14 加）：与渠道格完全同构 —— inline-flex 居中排图标
   与名字，外层负责截断（min-width: 0），内层 .cli-text 是普通 inline
   测量锚点（不参与截断、不被压缩，见 CONTENT_MEASURE 的 client 一栏）。
   图标本身是 mask 渲染的 span（见 ClientIcon.vue），align-items: center
   让它与文字基线视觉对齐。 */
.cli-cell { display: flex; justify-content: center; align-items: center; gap: 6px; min-width: 0; }
.cli-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

/* 空值占位符（渠道 / 密钥没有值时显示 —）。
   其它四个视图都有这条，只有这里漏了 —— 漏掉的表现是占位符用了正文色，
   比旁边的真实值还显眼，而它本该是「这里什么都没有」 */
.muted { color: var(--color-text-secondary); }

/* 费用格里的文本包一层，作为该列的测量锚点（见 CONTENT_MEASURE）。
   必须是普通 inline：inline-block 会参与行盒并改变单元格行高
   （ui-spec 第 10 条实测 41px → 49px），而 inline 盒子的 rect 宽度
   就是文本自身的宽度，正好是要量的那个数。nowrap 保证金额这类
   定长文本不会被折行拆开。 */
.txt-cell { white-space: nowrap; }

/* 思考胶囊（并入模型列，2026-09-18 起替代独立的「思考」列与色点）。
   形态与模型/密钥的 GroupTag 完全同款（padding、圆角、字号、字重、
   淡底与描边的混合比例全部一致）—— 同一行的两个胶囊是同一族的东西，
   只是颜色不同：档位色由模板注入 CSS 变量 --pill-color（THINKING_COLORS
   的值），新增档位只改映射表。
   文字色不能直接用档位原色：那些预设色是给「色点」挑的，当正文写在
   13% 淡底上多数不达 4.5:1（#faad14 只有 1.74:1）——沿用 GroupTag 的
   结论，浅色主题 oklab 混黑、深色主题混白，档位之间仍保有区分度。
   2026-09-18 二次调整：**胶囊不做任何动效**（站主点名）——之前的
   灵光迸发/脉动/呼吸整套撤掉，档位只靠颜色区分。 */
.model-cell {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  white-space: nowrap;
}
.think-pill {
  --tp: var(--pill-color, var(--color-text-secondary));
  display: inline-block;
  padding: 1px 8px;
  border-radius: var(--radius-control);
  border: 1px solid color-mix(in oklab, var(--tp) 32%, transparent);
  background: color-mix(in oklab, var(--tp) 13%, transparent);
  color: color-mix(in oklab, var(--tp) var(--pill-ink-mix-amount), var(--pill-ink-mix-color));
  font-size: var(--font-size-sm);
  font-weight: 500;
  line-height: 20px;
  white-space: nowrap;
  vertical-align: middle;
}

/* 思考列的测量锚点（见 CONTENT_MEASURE.thinking）。
   去掉胶囊后这一格就是普通 inline 文字，rect 恒为文字真实宽度 ——
   正是该量的东西。不再有「外层 flex 压扁内层」的问题，
   所以可以直接量它本身（.think-pill / .think-text 那两层已不存在）。 */
.think-level {
  display: inline;
  /* 绝不折行：档位词是**原子内容**，"medium" 折成 "mediu / m" 会被读成
     两个东西。列宽算得再准也可能差 1px（字体渲染、字距、浏览器取整），
     nowrap 让那种误差表现为「溢出后被 ellipsis 截断」而不是「折行」——
     前者至少还是一个词，后者直接变成错的信息。
     与速度列 .spd-cell、渠道列 .chan-text 等同一处理。 */
  white-space: nowrap;
}

/* ---- 状态徽标（2026-09-27 感官升级）----
   前置指示点 + 轻质药丸，取代 a-tag。形态与 think-pill / stream-pill 同族
   （描边 + 13% 淡底 + 圆角 + 12px），描边/底/文字的混合比例也沿用同一套
   验证过的对比度处理（浅色混黑 60%、深色混白 55%）。

   指示点的节奏按语义分级 —— 动画是「需要注意」的语言，不是装饰：
     green  静止（一屏几十行 2xx，绿点集体呼吸整个表都在噪动）
     orange 慢呼吸（429：被限流了，值得余光注意到）
     red    快闪（5xx：失败了，必须第一时间被看到）
   default（非 2xx/429/4xx 的奇数值）与 green 一样静止、走中性灰。 */
.status-pill {
  --sp: var(--color-gray);
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 0 5px;
  border-radius: var(--radius-control);
  border: 1px solid color-mix(in oklab, var(--sp) 32%, transparent);
  background: color-mix(in oklab, var(--sp) 13%, transparent);
  color: color-mix(in oklab, var(--sp) var(--pill-ink-mix-amount), var(--pill-ink-mix-color));
  font-size: var(--font-size-sm);
  font-weight: 500;
  line-height: 20px;
  white-space: nowrap;
  vertical-align: middle;
  font-variant-numeric: tabular-nums;
  cursor: default;
}
.status-pill.is-green { --sp: var(--color-green); }
.status-pill.is-orange { --sp: var(--color-orange); }
.status-pill.is-red { --sp: var(--color-red); }
.status-pill .dot {
  flex: 0 0 4px;
  width: 4px;
  height: 4px;
  border-radius: 50%;
  background: currentColor;
}
.status-pill.is-orange .dot {
  animation: status-breathe 2.6s ease-in-out infinite;
}
.status-pill.is-red .dot {
  animation: status-blink 1.1s ease-in-out infinite;
}
.status-spec-icon {
  font-size: var(--font-size-2xs);
  line-height: 1;
}
.status-pill.is-429 {
  border-color: color-mix(in oklab, var(--color-orange) 50%, transparent);
}
.status-pill.is-504 {
  border-color: color-mix(in oklab, var(--color-red) 50%, transparent);
}
@keyframes status-breathe {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.35; }
}
@keyframes status-blink {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.15; }
}

/* 速度列（2026-09-21）：每秒词元输出速度，流式行在数值前带「流」胶囊。
   胶囊与 think-pill 同一套视觉语言（描边 + 淡底 + 圆角 + 12px），
   颜色取输出紫 var(--token-output) —— 与词元格「↓ 输出」同色同族：
   速度本来就是输出词元的导数，颜色跟着语义走。深浅主题的混黑/混白
   比例沿用 think-pill 验证过的对比度处理。
   数值用等宽数字（tabular-nums）：同列上下扫的时候数位对齐。 */
.spd-cell {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
}
.stream-pill {
  --tp: var(--token-output);
  display: inline-block;
  padding: 1px 8px;
  border-radius: var(--radius-control);
  border: 1px solid color-mix(in oklab, var(--tp) 32%, transparent);
  background: color-mix(in oklab, var(--tp) 13%, transparent);
  color: color-mix(in oklab, var(--tp) var(--pill-ink-mix-amount), var(--pill-ink-mix-color));
  font-size: var(--font-size-sm);
  font-weight: 500;
  line-height: 20px;
  white-space: nowrap;
  transition: all 0.2s var(--ease-expo);
}
.stream-pill.is-fast {
  background: color-mix(in oklab, var(--color-primary) 22%, transparent);
  color: var(--text-primary-ink);
  border-color: color-mix(in oklab, var(--color-primary) 45%, transparent);
  box-shadow: 0 0 6px color-mix(in oklab, var(--color-primary) 20%, transparent);
}
.stream-pill.is-muted {
  border-color: var(--color-border);
  background: color-mix(in oklab, var(--color-text-secondary) 12%, transparent);
  color: var(--color-text-secondary);
}
.spd-cell.is-oneshot .spd {
  color: var(--color-text-secondary);
}
/* 数值轨道**定宽**（2026-09-23 修，站主反馈「速度数量不同时左边的『流』样式
   不在同一纵向水平线上」）：速度是「输出词元 ÷ 耗时」，位数随请求变
   （73 / 162 / 2800），而这一块在单元格里是居中的 —— 轨道跟着内容伸缩时，
   整块宽度逐行不同，居中所处的位置自然也不同，左侧那枚胶囊就左右跳。
   这与「任务耗时」是同一个成因（ui-spec 第 10 条记了那次的实测：竖条 x 有两个
   位置、词元内容块左缘漂 9.38px），处理方式也照它 —— .dur 用
   minmax(94px, auto) 把文本轨道托住，这里给数值一个最小宽度。
   66px 按「列最窄时的可用宽度」倒推：速度列下限 118px 减左右内边距 16px 得
   102px，再减去胶囊（12px 字 + 左右各 8px 内边距 + 1px 边框 ≈ 30px）与间距 6px。
   库里实测最大 7000 tok/s（p99 是 268），四位数放得下；真出现五位数时
   min-width 会按内容让开，不会压到相邻单元格。 */
.spd {
  font-variant-numeric: tabular-nums;
  min-width: 66px;
}

/* 兜底说明：跟在上游模型那一项下面的一行解释。
   用次要色且不加底色 —— 它是「为什么这两个值不一样」的解题过程，
   不是告警（请求本身成功了），抢眼会让人以为出了问题 */
.fallback-note {
  margin-top: 4px;
  font-size: var(--font-size-sm);
  line-height: 1.6;
  color: var(--color-text-secondary);
}

/* 错误原文：详情里唯一保留的代码块（排障时最常看的就是上游报错） */
.err-box {
  font-family: var(--font-family-mono);
  max-height: 160px;
  overflow: auto;
  padding: 8px;
  font-size: var(--font-size-sm);
  line-height: 1.6;
  white-space: pre-wrap;
  word-break: break-all;
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-control);
  /* 错误详情是正文，用 --text-red（白底 5.44:1）而不是 --color-red（3.90:1） */
  color: var(--text-red);
}

/* ---- 协议转译流（方案 6） ---- */
.proto-flow {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  font-size: var(--font-size-sm);
}

.proto-badge {
  padding: 1px 7px;
  border-radius: var(--radius-control);
  background: color-mix(in oklab, var(--color-border) 45%, transparent);
  border: 1px solid var(--color-border);
  font-family: var(--font-family-mono);
  color: var(--color-text);
}

.proto-badge.in {
  border-color: color-mix(in oklab, var(--color-primary) 35%, var(--color-border));
}

.proto-arrow {
  color: var(--text-primary-ink);
  font-size: var(--font-size-2xs);
}

.proto-tag {
  font-size: var(--font-size-2xs);
  padding: 1px 6px;
  border-radius: 999px;
}

.proto-tag.is-trans {
  background: color-mix(in oklab, var(--color-orange) 15%, transparent);
  color: var(--text-amber);
  border: 1px solid color-mix(in oklab, var(--color-orange) 30%, transparent);
}

.proto-tag.is-direct {
  background: color-mix(in oklab, var(--color-green) 12%, transparent);
  color: var(--text-green);
  border: 1px solid color-mix(in oklab, var(--color-green) 25%, transparent);
}

.proto-tag.is-relay {
  background: color-mix(in oklab, var(--color-border) 40%, transparent);
  color: var(--text-gray);
  border: 1px solid var(--color-border);
}

.proto-tag.is-cache {
  background: color-mix(in oklab, var(--color-border) 25%, transparent);
  color: var(--text-blue);
  border: 1px solid var(--color-border);
}

.trail-proto {
  font-family: var(--font-family-mono);
  font-size: var(--font-size-2xs);
  color: var(--text-gray);
}

/* ---- 终端复现测试台（方案 6） ---- */
.terminal-box {
  margin-top: 4px;
  border-radius: var(--radius-control);
  background: #14161b;
  border: 1px solid rgba(255, 255, 255, 0.1);
  overflow: hidden;
  box-shadow: 0 4px 14px rgba(0, 0, 0, 0.35);
}

.terminal-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 5px 8px;
  background: #1c1f26;
  border-bottom: 1px solid rgba(255, 255, 255, 0.08);
}

.term-dots {
  display: inline-flex;
  gap: 5px;
}

.term-dots i {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  display: inline-block;
}

.dot-red { background: #ff5f56; }
.dot-yellow { background: #ffbd2e; }
.dot-green { background: #27c93f; }

.term-title {
  font-size: var(--font-size-xs);
  font-family: var(--font-family-mono);
  color: rgba(255, 255, 255, 0.6);
  flex: 1;
}

.term-copy {
  color: rgba(255, 255, 255, 0.75) !important;
  font-size: var(--font-size-xs);
  padding: 0 4px;
  height: 20px;
}

.term-copy:hover {
  color: #ffffff !important;
}

.terminal-code {
  margin: 0;
  padding: 8px 10px;
  font-family: var(--font-family-mono);
  font-size: var(--font-size-xs);
  line-height: 1.5;
  color: #73d13d;
  white-space: pre-wrap;
  word-break: break-all;
  max-height: 140px;
  overflow-y: auto;
}

/* 失败链路（retry_trail）：每次失败尝试一行 —— 渠道、状态码、错误摘要、
   该次消耗。组织为故障转移击穿管道（方案 4） */
.trail-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  width: 100%;
  position: relative;
  padding-left: 14px;
  border-left: 2px dashed color-mix(in oklab, var(--color-red) 35%, var(--color-border));
}
.trail-row {
  display: flex;
  align-items: baseline;
  gap: 8px;
  font-size: var(--font-size-sm);
  line-height: 20px;
  min-width: 0;
  position: relative;
}
.trail-row::before {
  content: '';
  position: absolute;
  left: -18px;
  top: 7px;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--color-red);
  box-shadow: 0 0 4px var(--color-red);
}
.trail-idx {
  color: var(--color-text-secondary);
  font-variant-numeric: tabular-nums;
  flex: 0 0 auto;
}
.trail-ch {
  font-weight: 500;
  flex: 0 0 auto;
}
.trail-code {
  color: var(--text-red);
  font-variant-numeric: tabular-nums;
  flex: 0 0 auto;
}
.trail-err {
  color: var(--color-text-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
  flex: 1 1 auto;
}
.trail-tokens {
  color: var(--color-text-secondary);
  flex: 0 0 auto;
  font-variant-numeric: tabular-nums;
}

/* 换渠道前的等待。用橙色而不是次要色：它出现就说明这次请求打在了
   与上一次相同的上游上 —— 值得看一眼，而不是被当作常规信息划过。
   橙色与同文件里「用量为估算值」等提示标签同一套语义色。

   文字色用 --text-amber 而不是 --color-orange：后者是填充/图表档，
   #f59e0b 压卡片只有 2.15:1，达不到 AA 正文的 4.5:1。 */
.trail-wait {
  color: var(--text-amber);
  flex: 0 0 auto;
  font-variant-numeric: tabular-nums;
}

/* ---- 入场动效所在的那一层 ----
   （效果本身的样式全部搬去了 components/NewLogEffect.vue，这里只留这一层的
   定位与弹性语义 —— 它是动效层的坐标原点，也是「表头与分页之外的剩余高度」的
   传递起点。）

   为什么效果不画在 tr 的 ::after 上（第一版的做法，也是踩过的坑），
   以及三档各自怎么实现，见 NewLogEffect.vue 顶部那段；位置测量见脚本里
   fxTargets 的注释。这一层要说的只有三件事：

   1. 它是 position: relative + overflow: hidden：absolute 的动效层以它为原点，
      超出容器的部分被裁掉，不会撑出滚动条。

   2. 它**不会**影响固定列的吸附：那些 sticky 单元格最近的滚动祖先是
      .ant-table-body（它自己有 overflow: auto），比这一层更近。

   3. is-new 这个类**不带任何样式**，只是「这一行正在做入场动画」的标记 ——
      效果样式挂在效果层（扫光 / 光晕带）或单元格上（滑入 / 呼吸底），
      挂回这个类就等于把伪元素塞回 tr。 */
.log-table {
  position: relative;
  overflow: hidden;
  /* 面板里除表头与分页之外的高度都归表格（见下面那条弹性链）。
     这几行只在「面板是弹性容器」时才起作用 —— 那是看板给的（DashboardView 的
     .dashboard > .panel:last-child），面板不在看板里时它们没有副作用。 */
  flex: 1 1 auto;
  min-height: 0;
  display: flex;
  flex-direction: column;

  /* 滚动锚定：**保留但是不要依赖它**。
     2026-09-25 实测：Chrome 的原生锚点补偿在最小页面（div 行 / table 行）
     上有效，但在本项目的日志表上**不生效** —— 纯 DOM 顶部插入（绕过 Vue）、
     余量 344px 充足、祖先链上无 overflow-anchor:none，scrollTop 仍不变、
     被跟踪的行下移 44px；又逐个排除了固定列 sticky、table-layout、
     .log-table 的 overflow:hidden，均无改善。成因在 Chromium 内部，不再猜。

     所以「正在读的那一行不被顶走」由 insertFresh 里的 captureAnchor /
     restoreAnchor 用 JS 显式完成（量锚点 → 插行 → 按差值补 scrollTop）。这里保留 auto
     只是不主动关掉浏览器这一层：它在别的场景（字体加载、行高微调导致的重排）
     仍可能帮上忙，而把它设成 none 只会白白丢掉那点好处。 */
}
.log-table :deep(.ant-table-body) {
  overflow-anchor: auto;
}

/* ---- 行的键盘焦点环（2026-10-11）----
   行现在带 roving tabindex（见 rowProps）：整张表在 Tab 序里只占一个停靠点，
   进入后用 ↑ / ↓ 换行、回车开详情。
   全站那条 :focus-visible 把环画在元素**外面**（outline-offset 取正值）——
   对按钮是对的，但对表格行会压住上下相邻的行，看起来像两行都被选中了。
   这里改成画在行内。!important 是必需的：全站那条也带 !important，
   不加压不过它（同因的还有 theme.css 里表头对齐、图标按钮那几条）。
   环色仍走 --focus-ring 令牌，12 套主题各自成立。 */
.log-table :deep(tr[data-row-key]:focus-visible) {
  outline: var(--focus-ring) !important;
  outline-offset: -2px !important;
}

/* 键盘穿梭活动行聚光灯（方案 9：Vim 穿梭与环境聚光灯） */
.log-table :deep(tr.is-active-row > td) {
  background: color-mix(in oklab, var(--color-primary) 8%, var(--color-fg)) !important;
  box-shadow: inset 0 1px 0 color-mix(in oklab, var(--color-primary) 32%, transparent),
              inset 0 -1px 0 color-mix(in oklab, var(--color-primary) 32%, transparent);
}

/* 抽屉里的字段复制按钮：与列表操作列同一枚 .table-icon-btn，只把左边距收紧
   （描述列表里默认 inline 间距会让图标离值很远，看起来不属于这一行）。 */
.desc-copy {
  margin-left: 4px;
}

/* 客户端 UA 原文（详情抽屉）：等宽小字 + 强制断行。
   UA 是「给机器看」的那一份（含括号、分号、注释段），与上面那行显示名
   是两种语气，所以用等宽体 + 次要色区分层级；它经常超过一行（完整 UA
   可达 120+ 字符），break-all 是必需的 —— 不断行会把抽屉内容撑出横向
   滚动条，而 UA 里没有可依赖的断词点（一长串标识符加斜杠）。 */
.ua-text {
  margin-top: 4px;
  font-family: var(--font-family-mono);
  font-size: var(--font-size-sm);
  color: var(--color-text-secondary);
  word-break: break-all;
}

/* 紧凑密度（2026-10-11）：只收上下内边距 —— 行高的下限由内容决定
   （词元那一格两排共用一个网格，.token-cell 实测 30px），压到 0 也只能再省 6px。
   实测 44px → 39px、可视行数 13.4 → 15.2（`.shots/verify-ux-2026-10-11.mjs`
   的 A7 组量的是真实行高，不是「类名加上了」）。
   !important 是必需的：antd 用 CSS-in-JS 在运行时给 size="small" 插
   `padding: 8px`，那条与本条同级权重、但更晚进 head。 */
.log-table.is-compact :deep(.ant-table-tbody > tr > td) {
  padding-top: 3px !important;
  padding-bottom: 3px !important;
}

/* 首屏加载中占位：只留高度，不留文字（空的表体由 antd 的 loading 转圈表达）。
   24px 与 EmptyState 的小号高度接近，避免加载完成时空表体高度跳一下。 */
.loading-quiet {
  display: block;
  height: 24px;
}

/* ---- 把面板剩下的高度一路传到表体 ----
   看板整页锁高，面板是那块吃掉剩余高度的元素，而 antd 的表格从外层到表体之间
   隔着五六层 div —— 每一层都要把弹性传下去，断在哪一层，高度就停在哪一层：
   表体会退回「按内容全长」（50 行 2062px），整页立刻出现大滚动条。
   回归脚本：.shots/verify-bottom-align.mjs。

   表头与分页是固定高度（表头 39px；分页 24px 加上下各 16px 外边距），
   只让表体伸缩 —— 分页因此被压到面板底部，跟着面板底边走。 */
.log-table :deep(.ant-table-wrapper),
.log-table :deep(.ant-spin-nested-loading),
.log-table :deep(.ant-spin-container),
.log-table :deep(.ant-table),
.log-table :deep(.ant-table-container) {
  flex: 1 1 auto;
  min-height: 0;
  display: flex;
  flex-direction: column;
}

.log-table :deep(.ant-table-header),
.log-table :deep(.ant-pagination) {
  flex: 0 0 auto;
}

.log-table :deep(.ant-table-body) {
  flex: 1 1 auto;
  min-height: 0;
}

/* 面板自己的占位态（加载 / 首次加载失败）也跟着撑满：否则错误提示会贴在
   一块空面板的最上面。DataState 在别处仍然是普通块，不受影响。 */
.panel :deep(.ds-panel) {
  flex: 1 1 auto;
}

/* 日志队列水位条与列表小工具条（实时状态 +「仅失败」开关）2026-09-26 应站主要求
   移除，下面的样式随之删除；分页此前为给水位条让位加的 margin-bottom 一并撤掉。 */

/* ---- 面板提示行（2026-10-11 收拢）----
   排序口径说明 / 生效中的排障条件 / 第 1 页之外攒下的新日志，三者共用这一行。
   没有内容时整行不渲染（v-if 在模板上），所以它不会在常态下占任何高度 ——
   面板顶部的 40px 标题栏 2026-09-26 被特意删掉过，这里不能又长出一条常驻条。
   flex-wrap：窄屏上三样东西并排会溢出，换行比横向滚动好。 */
.panel-hints {
  flex: none;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  margin-bottom: 6px;
}

/* 条件胶囊与看板工具栏上那两枚说的是同一件事，所以观感对齐 antd tag：
   小字号、圆角、1px 描边、浅底。自绘而不是用 a-tag closable 的原因见模板注释
   （它的关闭图标 tabindex="-1"，键盘到不了）。
   关闭按钮是**真正的 button**：Tab 能到、回车能触发，且 28px 的命中区
   （WCAG 2.2 的 2.5.8 下限 24px）在触屏上也点得中。 */
.hint-chip {
  display: inline-flex;
  align-items: center;
  gap: 2px;
  padding: 0 2px 0 8px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-control);
  background: var(--color-bg);
  color: var(--color-text-secondary);
  font-size: var(--font-size-sm);
  line-height: 20px;
}

.hint-chip-text {
  max-width: 200px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.hint-chip-close {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 20px;
  height: 20px;
  padding: 0;
  border: none;
  border-radius: var(--radius-control);
  background: none;
  color: inherit;
  font-size: var(--font-size-2xs);
  cursor: var(--cursor-hand);
}

.hint-chip-close:hover {
  background: var(--color-icon-hover-bg);
  color: var(--text-primary-ink);
}

/* 「有 N 条新日志，回第 1 页查看」。做成按钮：它是可点的下一步。
   配色走主色文字令牌（--text-primary-ink，浅深底都达 AA）—— 用 --color-primary
   在白底上只有 3.32:1，读不清。 */
.pending-new {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 1px 8px;
  border: 1px solid var(--color-primary-a20);
  border-radius: var(--radius-pill);
  background: var(--color-primary-a20);
  color: var(--text-primary-ink);
  font-family: inherit;
  font-size: var(--font-size-sm);
  cursor: var(--cursor-hand);
}

.pending-new:hover {
  border-color: var(--color-primary);
}

/* 未定价快照（priced === false）显式标注，不混成 0 元 */
.is-unpriced { color: var(--text-amber); }
.unpriced-cost { color: var(--text-amber); font-weight: 600; }
</style>