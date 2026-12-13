# 前端组件体系与 Mock 判题引擎

本文档基于 `实验/Front-end/judge-front` 源码现状，完整覆盖 `src/components/**/*`（17 个文件）与 `src/api/mock/*`（9 个文件），共计 **26 个文件 / 5,942 行**。

---

## 一、总体架构与核心设计亮点

### 1.1 组件分层复用图

```mermaid
flowchart TB
  subgraph Shell["全局壳层与反馈组件"]
    AppShell["AppShell.vue\n全局导航/角色菜单/flush模式"]
    ToastHost["ToastHost.vue\n全局Toast队列渲染"]
    ListState["ListState.vue\n加载骨架/错误重试/空状态"]
    EmptyState["EmptyState.vue\n空状态占位"]
    PagerBar["PagerBar.vue\nQOJ风格分页栏"]
    StateTag["StateTag.vue\n9类业务状态标签"]
    VerdictBadge["VerdictBadge.vue\n8类判题结论徽章"]
    ExamCountdown["ExamCountdown.vue\n服务端校时倒计时"]
    MarkdownView["MarkdownView.vue\n白名单XSS防护Markdown渲染"]
    CodeEditor["CodeEditor.vue\nMonaco异步挂载与Textarea回退"]
  end

  subgraph Workbench["工作台核心组件 (WorkbenchView)"]
    ProblemRail["ProblemRail.vue\n左侧导航轨+题号网格"]
    ProblemStatement["ProblemStatement.vue\n题面/样例复制/限制卡片"]
    EditorPane["EditorPane.vue\n语言切换/字节统计/草稿条/幂等重试"]
    ResultPanel["ResultPanel.vue\n5步进度条/源码切换/考试裁剪"]
  end

  subgraph Domain["题库与教师专用组件"]
    ProblemStatsTab["ProblemStatsTab.vue\n个人提交统计/判定与语言分布"]
    VersionCasesPanel["VersionCasesPanel.vue\n测试点列表/单侧更新与显式清空"]
  end

  ListState --> EmptyState
  ProblemStatement --> MarkdownView
  EditorPane --> CodeEditor
  ResultPanel --> StateTag
  ResultPanel --> VerdictBadge
  ProblemStatsTab --> ListState
  ProblemStatsTab --> StateTag
  ProblemStatsTab --> VerdictBadge
  VersionCasesPanel --> StateTag
```

### 1.2 浏览器端 Mock 判题引擎工作流

```mermaid
flowchart TD
  Req["http.ts 拦截请求\nUSE_MOCK=true"] --> HandleMock["handleMock(req)\n模拟延迟 120~300ms"]
  HandleMock --> Tick["tickValidation()\nVALIDATING 超过 4s 自动转 READY"]
  Tick --> Router["routeMockRequest()"]
  Router --> Student["handleStudentRoute\n认证/题库/提交/考试/成绩"]
  Router --> Teacher["handleTeacherRoute\n题库版本/测试点/组卷/发布/阅卷"]
  Router --> Admin["handleAdminRoute\n用户停启用/任务列表/人工恢复/审计"]

  Student -->|POST /submissions| Idemp{"Idempotency-Key\n与 requestHash 校验"}
  Idemp -->|命中且同载荷| ReturnExist["幂等返回已有 submissionId"]
  Idemp -->|命中但载荷不同| Err409["409 IDEMPOTENCY_CONFLICT"]
  Idemp -->|新提交| Quota{"未完成提交 >= 3?"}
  Quota -->|是| Err429["429 USER_QUOTA_EXCEEDED\nRetry-After: 2s"]
  Quota -->|否| Enqueue["写入 submissions Map\nstatus=QUEUED"]

  Student -->|GET /submissions/:id| Detail["submissionDetail(s, viewer)"]
  Detail --> Timeline["judgeTimeline(elapsed)\n0~1.2s QUEUED -> 1.2~2.6s COMPILING\n2.6~4.2s RUNNING -> 4.2~5s REPORTING -> FINISHED"]
  Timeline --> JudgeSrc["judgeSource()\n语法/运行故障/题号特征判定"]
  JudgeSrc --> Crop{"EXAM 且 STUDENT?"}
  Crop -->|是| MaskExam["VERDICT_ONLY 裁剪\ncases=[], totalCaseCount=0, verdictReason=null"]
  Crop -->|否| FullOut["返回完整逐点结果与差异"]
```

### 1.3 Round 2 关键工程与安全机制

1. **`MarkdownView.vue` 占位符隔离与协议白名单防 XSS**：
   - 渲染管线严格按「提取行内代码 `` `...` `` → 提取行内公式 `$...$` → 提取白名单链接 `[label](url)` → 剩余文本整体 `escapeHtml` → 应用粗体/斜体 → 还原 `\uE000T{idx}\uE001` 占位符」执行。
   - 公式 `renderMath()` 仅转义一次 HTML（避免 `<` / `>` 二次转义为 `&amp;lt;`），链接通过 `URL` 解析强制限制仅放行 `http:`、`https:`、`mailto:`，拦截 `javascript:` 与 `data:` 注入。
2. **`CodeEditor.vue` 异步挂载防泄漏与快捷键守卫**：
   - `onMounted` 动态 `Promise.all` 加载 `editor.api`、C++/Python/Java 语法定义与 `editor.worker?worker`。在 `await` 前后及创建实例前均检查 `unmounted || !host.value`，防止组件在异步加载期间卸载导致孤儿实例或内存泄漏。
   - 若加载失败（离线或 CSP 拦截 Worker），自动置 `failed = true` 降级为等宽 `<textarea>`，保障提交主链路不断。
   - `triggerSubmit()` 内置 `if (props.readOnly) return` 守卫，在 Monaco `Ctrl/Cmd+Enter` Action 与回退 `<textarea>` 键盘事件中统一拦截只读态提交。
3. **`ResultPanel.vue` 考试 `VERDICT_ONLY` 渲染策略**：
   - 当 `isExam` 为 `true` 时，`visibleCases` 计算属性直接返回 `[]`，隐藏逐点测试表与 `acPeak` 峰值耗时/内存统计，并在评测完成后展示 `submission.policyNote` 提示框；同时配合 Mock 后端 `submissionDetail()` 在考试学生视角下将 `cases`、`totalCaseCount`、`verdictReason` 及 `workerId`/`leaseUntil`/`infraErrorCode` 全部裁剪。
4. **`VersionCasesPanel.vue` 防重与显式清空**：
   - `saving` 互斥锁防止重复点击；支持单侧更新（留空输入或期望输出则保留原内容）与显式清空（`clearInput` / `clearExpected` 复选框发送 `content: ''`）。
   - 若输入侧保存成功但期望输出侧失败，精准提示并仅清空已成功一侧的表单输入，避免用户重复上传。
5. **Mock 引擎与真实后端状态机/权限边界对齐**：
   - 完整实现 `401 UNAUTHENTICATED/ACCOUNT_DISABLED`、`403 FORBIDDEN/NOT_A_MEMBER/NOT_IN_PAPER`、`404`、`409`（`STALE_REVISION`、`VERSION_VALIDATING`、`VERSION_READY`、`PAPER_SEALED`、`EXAM_STARTED`、`GRADES_BLOCKED`、`CANNOT_DISABLE_SELF` 等）、`422`、`429 Retry-After`。
   - 考试状态由 `examStateOf()` 基于当前时间与 `gradesPublishedAt` 动态推导（`DRAFT` / `SCHEDULED` / `RUNNING` / `GRADING` / `CLOSED` / `CANCELED`），成绩发布前执行 `gradeSummary()` 阻塞项检查。

---

## 二、通用基础组件（`src/components`）

### 实验/Front-end/judge-front/src/components/AppShell.vue

- **文件定位与行数**：全局应用壳层组件（463 行），负责顶部导航栏、角色权限菜单过滤、Mock 模式标识、用户下拉菜单、主内容区插槽及页脚渲染。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`flush?: boolean`（为 `true` 时主区域占满视口高度 `calc(100dvh - var(--nav-h))` 且隐藏页脚，用于工作台全屏分栏）。
  - Slots：默认插槽 `<slot />` 承载页面主体。
  - 内部状态：`menuOpen`（用户菜单开关）、`userMenuHost`（DOM 引用）、计算属性 `mainNav` / `manageNav` / `roleLabel` / `homePath`。
- **实现逻辑与关键算法**：
  - 基于 `navItems` 配置表按 `auth.role` 过滤 `main`（题库、考试、提交记录）与 `manage`（题库管理、试卷、考试管理、评测运维、账户）两组导航，并通过 `isActive(to)` 匹配当前路由高亮。
  - `onMounted` 注册 `document` 级 `click`（点击外部区域关闭菜单）与 `keydown`（`Escape` 关闭菜单）监听；`onLogout` 先关闭菜单、调用 `auth.logout()` 后跳转登录页。
- **边界、容错与依赖关系**：
  - `onBeforeUnmount` 清理两个全局事件监听器，防止内存泄漏。
  - 依赖 `useAuthStore`、`ROLE_HOME`、`USE_MOCK`；被除登录页外的所有业务视图复用。

### 实验/Front-end/judge-front/src/components/CodeEditor.vue

- **文件定位与行数**：代码编辑器组件（299 行），封装 Monaco Editor 的按需异步加载、主题定制、双向绑定及降级纯文本编辑器。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`modelValue: string`、`readOnly?: boolean`（默认 `false`）、`language?: string`（默认 `'cpp'`）、`ariaLabel?: string`（默认 `'代码编辑器'`）。
  - Emits：`update:modelValue`、`submit`。
  - Expose：`focus()` 方法聚焦 Monaco 编辑器。
  - 内部状态：模块级 `monacoEnvReady`、组件内 `host` / `fallbackValue` / `failed` / `ready` / `editorRef` / `monacoRef`、`disposable` / `actionDisposable` / `applyingExternal` / `unmounted`。
- **实现逻辑与关键算法**：
  - `onMounted` 并行动态导入 `editor.api`、C++/Python/Java 语法注册与 `editor.worker?worker`，首次初始化时配置 `MonacoEnvironment.getWorker` 并注册 `judge-light` 主题。
  - 通过 `applyingExternal` 标志位隔离外部 `watch(() => props.modelValue)` 触发的 `editor.setValue()`，避免循环触发 `onDidChangeModelContent`。
  - 切换 `props.language` 时调用 `monacoApi.editor.setModelLanguage()` 原地切换高亮，保留编辑状态与撤销栈。
  - 注册 `Ctrl/Cmd + Enter` 快捷键绑定至 `triggerSubmit()`，内部校验 `if (props.readOnly) return`。
- **边界、容错与依赖关系**：
  - 异步加载前后均检查 `if (unmounted || !host.value) return`；加载异常时置 `failed = true` 降级为带相同快捷键守卫的 `<textarea>`。
  - `onBeforeUnmount` 置 `unmounted = true` 并依次 `dispose()` action、content listener、editor 及 model。
  - 被 `EditorPane.vue` 与 `ProblemVersionView.vue` 复用。

### 实验/Front-end/judge-front/src/components/EmptyState.vue

- **文件定位与行数**：通用空状态展示组件（28 行），提供统一的图标、标题、提示文案与操作插槽。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`title: string`、`hint?: string`、`icon?: string`（默认 `'◍'`）。
  - Slots：默认插槽 `<slot />`（用于放置操作按钮或链接）。
- **实现逻辑与关键算法**：纯展示型组件，使用 `aria-hidden="true"` 隐藏装饰性图标，按条件渲染 `hint` 段落。
- **边界、容错与依赖关系**：无外部状态依赖，被 `ListState.vue` 及各列表/详情页复用。

### 实验/Front-end/judge-front/src/components/ExamCountdown.vue

- **文件定位与行数**：考试倒计时徽章组件（40 行），基于校准后的服务端时间实时显示剩余时间。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`prefix: string`、`targetIso: string`。
  - 内部状态：调用 `useCountdown(() => auth.serverNow(), () => props.targetIso)` 获取 `remainingMs` 与 `expired`。
- **实现逻辑与关键算法**：`display` 计算属性在 `remainingMs === null` 时返回 `'—'`，`expired` 时返回 `'00:00'`，否则调用 `formatDuration(remainingMs)` 格式化输出；到期后附加 `.exam-cd--expired` 警示色。
- **边界、容错与依赖关系**：依赖 `useAuthStore` 单调时钟校时、`useCountdown` 与 `formatDuration`；被 `ExamEntryView.vue`、`WorkbenchView.vue` 等考试相关页面复用。

### 实验/Front-end/judge-front/src/components/ListState.vue

- **文件定位与行数**：列表通用状态容器组件（88 行），统一处理加载骨架屏、错误提示与重试、空状态及正常内容渲染。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`loading: boolean`、`error: string`、`empty: boolean`、`emptyTitle?: string`、`emptyHint?: string`、`errorTitle?: string`、`skeletonRows?: number`（默认 `5`）。
  - Emits：`retry: []`。
  - Slots：默认插槽（正常内容）、`empty-action`（透传至 `EmptyState` 默认插槽）。
- **实现逻辑与关键算法**：按 `loading` → `error` → `empty` → 默认插槽的互斥分支顺序渲染；骨架屏使用 `aria-busy="true"`，错误态使用 `role="alert"` 并提供重试按钮触发 `emit('retry')`。
- **边界、容错与依赖关系**：依赖 `EmptyState.vue`；被 `ProblemStatsTab.vue` 及各端列表页广泛复用。

### 实验/Front-end/judge-front/src/components/MarkdownView.vue

- **文件定位与行数**：安全 Markdown 渲染组件（334 行），实现块级与行内语法解析、轻量数学排版及严格防 XSS 的白名单渲染。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`source: string`。
  - 内部常量与函数：`MATH_SYMBOLS`（19 组常见 LaTeX 符号映射）、`escapeHtml()`、`renderMath()`、`isSafeLinkUrl()`、`inline()`、`html` 计算属性。
- **实现逻辑与关键算法**：
  - **块级解析**：规范化 `\r\n` 为 `\n` 后逐行扫描，支持围栏代码块（` ``` `，内容直接 `escapeHtml`）、1–4 级标题（映射为 `<h2>`–`<h5>`）、分隔线、多行引用、无序/有序列表及连续段落合并。
  - **行内占位符隔离管线（`inline()`）**：
    1. 用 `\uE000T{index}\uE001` 占位提取行内代码 `` `...` ``（内部 `escapeHtml`）；
    2. 占位提取行内公式 `$...$`（`renderMath` 仅调用一次 `escapeHtml`，再替换 `MATH_SYMBOLS`、剥离未知命令反斜杠、解析 `^{}`/`^x` 与 `_{}`/`_x` 为 `<sup>`/`<sub>`）；
    3. 占位提取 `[label](url)`，经 `isSafeLinkUrl()` 使用 `new URL()` 校验仅放行 `http:`、`https:`、`mailto:`，且强制添加 `target="_blank" rel="noopener noreferrer"`；
    4. 对剩余纯文本整体 `escapeHtml`，再应用 `**粗体**` 与 `*斜体*`；
    5. 还原所有占位符。
- **边界、容错与依赖关系**：
  - 仅使用受控 `v-html`，原始 HTML 标签（如 `<script>`、`<img onerror=...>`）与非法协议链接（`javascript:`、`data:`）均被转义为纯文本。
  - 被 `ProblemStatement.vue` 等题面展示组件复用；对应单测见 `MarkdownView.spec.ts`。

### 实验/Front-end/judge-front/src/components/PagerBar.vue

- **文件定位与行数**：QOJ 风格分页导航栏组件（147 行），支持总数/区间显示与智能页码折叠。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`page: number`、`size: number`、`total: number`、`disabled?: boolean`。
  - Emits：`change: [page: number]`。
  - 内部计算属性：`totalPages`、`from`、`to`、`pageItems`。
- **实现逻辑与关键算法**：
  - `pageItems` 在总页数 `<= 7` 时全量展开；超过 7 页时固定首尾页与当前页前后各 1 页，中间间隙自动插入 `'ellipsis-left'` / `'ellipsis-right'` 省略号。
  - `go(page)` 将目标页钳制在 `[1, totalPages]`，仅当页码变化时触发 `emit('change', next)`。
- **边界、容错与依赖关系**：`total === 0` 时 `totalPages` 至少为 1、`from` 为 0；`disabled` 或边界页时禁用对应按钮。被题库、提交记录、管理端等分页列表页复用。

### 实验/Front-end/judge-front/src/components/StateTag.vue

- **文件定位与行数**：通用业务状态标签组件（148 行），统一映射 9 类枚举值到中文文案与语义色调。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`kind: StateTagKind`（`'submission' | 'exam' | 'version' | 'paper' | 'account' | 'visibility' | 'difficulty' | 'role' | 'sample'`）、`value: string`。
  - 导出类型：`StateTagKind`。
- **实现逻辑与关键算法**：`label` 计算属性基于 `@/api/types` 中的映射表（`SUBMISSION_STATUS_LABEL`、`EXAM_STATE_LABEL`、`VERSION_STATUS_LABEL`、`DIFFICULTY_LABEL`）及组件内 `ROLE_LABEL` 输出中文标签；`toneClass` 按 `kind` 与 `value` 分配 `live` / `blue` / `green` / `amber` / `red` / `neutral` 样式类。
- **边界、容错与依赖关系**：未知枚举值回退显示原始 `props.value` 与 `neutral` 色调。被 `ResultPanel.vue`、`ProblemStatsTab.vue`、`VersionCasesPanel.vue` 及各业务视图复用。

### 实验/Front-end/judge-front/src/components/ToastHost.vue

- **文件定位与行数**：全局 Toast 通知宿主组件（108 行），负责渲染与交互关闭全局消息队列。
- **Props / Emits / Slots / 内部状态或导出接口**：无 Props/Emits，直接订阅 `@/stores/toast` 导出的响应式 `toasts` 与 `dismissToast`。
- **实现逻辑与关键算法**：固定定位在视口右下角（`z-index: 100`），使用 `role="status" aria-live="polite"` 提升无障碍可读性，通过 `<TransitionGroup name="toast">` 实现进出场动效，点击任意卡片调用 `dismissToast(item.id)` 手动关闭。
- **边界、容错与依赖关系**：最大宽度受 `min(380px, calc(100vw - 32px))` 约束，长详情启用 `word-break: break-word`。挂载于根组件 `App.vue`。

### 实验/Front-end/judge-front/src/components/VerdictBadge.vue

- **文件定位与行数**：判题结论徽章组件（77 行），将 8 种 `Verdict` 映射为等宽代码缩写与中文说明。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`verdict: Verdict | null | undefined`、`placeholder?: string`（默认 `'评测中'`）、`size?: 'sm' | 'md'`（默认 `'md'`）。
- **实现逻辑与关键算法**：`toneClass` 映射 `AC`/`WA`/`CE`/`TLE`/`MLE`/`RE`/`OLE`/`SYSTEM_ERROR` 到对应 CSS 变量颜色，空值时显示 `…` 与 `placeholder`；窄屏（`<= 560px`）自动隐藏中文后缀仅保留等宽缩写。
- **边界、容错与依赖关系**：依赖 `VERDICT_LABEL`；被 `ResultPanel.vue`、`ProblemStatsTab.vue` 及提交列表/详情页复用。

### 实验/Front-end/judge-front/src/components/__tests__/MarkdownView.spec.ts

- **文件定位与行数**：`MarkdownView.vue` 的 Vitest 单元测试文件（48 行），验证数学公式转义、行内代码隔离与 XSS 防护。
- **Props / Emits / Slots / 内部状态或导出接口**：辅助函数 `renderMarkdown(source: string): HTMLElement`，通过 `createApp` + `h(MarkdownView, { source })` 挂载至临时 DOM 节点。
- **实现逻辑与关键算法**：覆盖 3 个核心测试用例：
  1. 数学公式中的 `<` / `>` 不发生二次转义（断言不含 `&amp;lt;` / `&amp;gt;`）；
  2. 行内代码内的 `*`、`$` 不被解析为斜体或公式；
  3. `<script>`、`<img onerror=...>` 被转义，`javascript:` / `data:` 链接被拦截，仅放行 `https:` 与 `mailto:` 并附带 `rel="noopener noreferrer"`。
- **边界、容错与依赖关系**：直接针对 `MarkdownView.vue` 的安全与排版边界回归测试。

---

## 三、工作台与业务组件（`src/components/{workbench,problem,teacher}`）

### 实验/Front-end/judge-front/src/components/problem/ProblemStatsTab.vue

- **文件定位与行数**：题目个人提交统计标签页组件（152 行），在前端聚合展示当前用户对特定题目的提交统计。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`submissions: SubmissionListItem[]`、`loading: boolean`、`error: string`。
  - Emits：`retry: []`。
- **实现逻辑与关键算法**：`stats` 计算属性遍历 `submissions` 统计总提交数、`AC` 次数、通过率（四舍五入百分比）、最近一次提交，并分别按 `verdict` 与 `language` 聚合计数与占比，按次数降序排列。
- **边界、容错与依赖关系**：通过 `ListState` 统一处理加载/错误/空状态；顶部明确提示全站统计待后续 `GET /problems/{id}/statistics` 接口接入。依赖 `ListState`、`StateTag`、`VerdictBadge`；被 `ProblemDetailView.vue` 复用。

### 实验/Front-end/judge-front/src/components/teacher/VersionCasesPanel.vue

- **文件定位与行数**：教师端题目版本测试点管理面板（241 行），提供测试点列表展示、新增/单侧更新及显式清空能力。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`versionId: string`、`cases: CaseMeta[]`、`editable: boolean`。
  - Emits：`updated: [draft: ProblemVersionDraft]`。
  - 内部状态：`saving`、`caseForm`（`ordinal`、`isSample`、`input`、`expected`、`clearInput`、`clearExpected`）、`editingExisting` 计算属性。
- **实现逻辑与关键算法**：
  - `watch(() => props.cases, { immediate: true })` 在非保存态下自动将默认序号推进至 `min(10, maxOrdinal + 1)`。
  - `editCase(ordinal)` 选中已有序号并清空表单输入/显式清空勾选框，允许仅填写输入或期望输出中的一侧，保留另一侧原内容。
  - `saveCase()` 校验序号为 `1–10` 整数、防重入锁 `saving`，按需串行调用 `teacherApi.uploadCase()` 上传 `input` 与 `expected`（勾选 `clearInput`/`clearExpected` 时发送空字符串 `''`）并即时 `emit('updated', latest)`。
- **边界、容错与依赖关系**：
  - 若 `input` 上传成功但 `expected` 失败，保留错误提示并仅重置 `input` 与 `clearInput`，提示教师直接重传期望输出；`editable=false`（非草稿态）禁用全部编辑控件。
  - 依赖 `teacherApi.uploadCase`、`StateTag`、`formatBytes`、`toast`；被 `ProblemVersionView.vue` 复用。

### 实验/Front-end/judge-front/src/components/workbench/EditorPane.vue

- **文件定位与行数**：做题工作台编辑器面板组件（210 行），整合语言选择、代码字节上限提示、本地草稿恢复横幅、代码编辑器与幂等重试错误条。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`modelValue: string`、`language: Language`、`availableLanguages: Language[]`、`readOnly?: boolean`、`submitting?: boolean`、`submitError?: string`、`submitNotice?: string`、`submitBlockedReason?: string`、`hasIdempotencyKey?: boolean`、`showDraftBanner?: boolean`、`draftFrom?: number | null`。
  - Emits：`update:modelValue`、`update:language`、`submit`、`discardDraft`。
- **实现逻辑与关键算法**：
  - 使用 `utf8ByteLength(props.modelValue)` 实时计算 UTF-8 字节数并与 `SOURCE_CODE_LIMIT_BYTES`（64 KB）比对标红。
  - `onLanguageChange(next)` 在当前内容为空或仍为原语言默认模板时自动切换为新语言模板；`copyCode()` 调用 `navigator.clipboard.writeText` 并弹出 Toast。
  - 当 `submitError` 且 `hasIdempotencyKey` 为真时，提供「用同一幂等键重试」按钮直接触发 `emit('submit')`。
- **边界、容错与依赖关系**：`readOnly` 时禁用语言下拉、清除草稿与插入模板操作；剪贴板 API 失败时降级提示手动复制。依赖 `CodeEditor`、`CODE_TEMPLATES`、`toast`；被 `WorkbenchView.vue` 复用。

### 实验/Front-end/judge-front/src/components/workbench/ProblemRail.vue

- **文件定位与行数**：工作台左侧导航轨与题目总览侧栏组件（399 行），支持练习题集与考试试卷的快速切题与作答状态可视化。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - 导出类型：`CellStatus = 'AC' | 'TRIED' | 'TODO'`、`SetCell` 接口。
  - Props：`cells: SetCell[]`、`currentProblemId: string`、`ready: boolean`、`isExam: boolean`、`examId?: string`。
- **实现逻辑与关键算法**：
  - 左侧 `72px` 导航轨提供「概览」「题目列表」「提交列表」及禁用的「排名（BR-12）」入口；右侧 `230px` 题目总览统计 `answeredCount`（非 `TODO` 题数）并以 5 列网格渲染题号方格，按 `cell.status` 与 `currentProblemId` 叠加对应状态样式。
  - `cellRoute(cell)` 根据 `isExam` 与 `examId` 动态生成 `exam-workbench` 或 `problem-workbench` 路由对象。
- **边界、容错与依赖关系**：`!ready` 时渲染 12 个骨架方格；`cells` 为空时显示「暂无题目」；响应式断点 `<= 1240px` 隐藏目录栏、`<= 1024px` 隐藏导航轨。被 `WorkbenchView.vue` 复用。

### 实验/Front-end/judge-front/src/components/workbench/ProblemStatement.vue

- **文件定位与行数**：题目描述与样例展示组件（319 行），兼容文档页与工作台两种布局模式。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`problem: ProblemDetail`、`mode?: 'document' | 'workbench'`（默认 `'document'`）、`isExam?: boolean`、`flipped?: boolean`、`isFullscreen?: boolean`。
  - Emits：`toggleFullscreen`、`toggleFlip`。
- **实现逻辑与关键算法**：
  - `statementMarkdown` 在 `workbench` 模式下用正则剥离正文开头重复的 `## 题目描述` 标题；工作台头部展示标题、考试分值标签、`全屏浏览`/`切换布局` 操作按钮及作者/单位信息。
  - 遍历 `problem.samples` 渲染双列输入/输出对比块，支持一键复制样例输入或输出；`isExam` 时渲染考试 `VERDICT_ONLY` 规则提示；`workbench` 模式底部展示代码长度、时间、内存限制卡片。
- **边界、容错与依赖关系**：窄屏（`<= 640px`）样例网格自动折为单列；依赖 `MarkdownView`、`formatBytes`/`formatMs`/`formatMemory`、`toast`；被 `WorkbenchView.vue` 与 `ProblemDetailView.vue` 复用。

### 实验/Front-end/judge-front/src/components/workbench/ResultPanel.vue

- **文件定位与行数**：工作台评测结果与源码回看面板组件（388 行），展示实时评测阶段推进、终态判定与样例差异对比。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - Props：`submission: SubmissionDetail | null`、`sourceCode: string`、`restoring: boolean`、`pollingActive: boolean`、`stepIndex: number`、`isExam: boolean`。
  - 内部状态：`tab: 'result' | 'code'`、`STEPS = ['已接收', '编译', '运行测试点', '回报结果', '完成']`、`MAX_AUTO_RETRIES = 2`。
- **实现逻辑与关键算法**：
  - 支持在「评测结果」与「我的源码」两个页签间切换；`pollingActive` 时在头部显示轮询间隔提示，存在 `submission` 时提供跳转 `submission-detail` 的链接。
  - 根据 `stepIndex` 与 `submission.status` 驱动 5 步进度条（`done` / `active` / `failed`）；分别针对 `RETRY_WAIT`（退避重试提醒）、`SYSTEM_ERROR`（基础设施故障说明）、`AC`（通过全部测试点及峰值 CPU/内存）渲染提示横幅。
  - **考试 `VERDICT_ONLY` 渲染策略**：`visibleCases` 在 `props.isExam` 为 `true` 时直接返回 `[]`，屏蔽逐点结果表与 `acPeak` 数据，并在 `submission.finishedAt` 后渲染 `submission.policyNote` 说明；非考试态下对有 `expectedOutput` 的样例点提供 `<details>` 展开对比期望与实际输出。
- **边界、容错与依赖关系**：处理 `restoring` 骨架态与 `!submission` 空态；依赖 `StateTag`、`VerdictBadge`、`formatDateTime`/`formatMs`/`formatMemory`；被 `WorkbenchView.vue` 复用。

---

## 四、Mock 内存数据与判题模拟器（`src/api/mock`）

### 实验/Front-end/judge-front/src/api/mock/index.ts

- **文件定位与行数**：Mock 后端统一入口（38 行），对外暴露与真实 HTTP 客户端适配层对接的 `handleMock()` 函数。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - 模块初始化时调用 `ensureSeededSubmissions()` 注入种子提交数据。
  - 导出：`handleMock(req: MockRequest): Promise<{ status: number; body: unknown; retryAfterMs?: number }>`。
- **实现逻辑与关键算法**：每次请求模拟 `120 + Math.random() * 180` ms 网络延迟，随后调用 `tickValidation()` 推进异步题目校验状态，并将路径分段后交由 `routeMockRequest()` 分发；捕获 `MockError` 转换为对应 HTTP 状态码与 `{ code, message, requestId }`，透传 `retryAfterMs`。
- **边界、容错与依赖关系**：未捕获异常统一兜底为 `500 INTERNAL`；被 `src/api/http.ts` 在 `USE_MOCK=true` 时调用。

### 实验/Front-end/judge-front/src/api/mock/handlers.ts

- **文件定位与行数**：Mock 路由总分发器（23 行），按学生/通用、教师、管理员三端顺序匹配路由。
- **Props / Emits / Slots / 内部状态或导出接口**：导出 `routeMockRequest(method, seg, query, body, headers): unknown`。
- **实现逻辑与关键算法**：依次调用 `handleStudentRoute`、`handleTeacherRoute`、`handleAdminRoute`，任一处理器返回 `{ handled: true, value }` 即返回结果；全部未命中则抛出 `MockError(404, 'NO_ROUTE', ...)`。
- **边界、容错与依赖关系**：统一收口路由未匹配异常；被 `index.ts` 调用。

### 实验/Front-end/judge-front/src/api/mock/helpers.ts

- **文件定位与行数**：Mock 引擎基础工具库（67 行），提供时间、哈希、UUID、分页与请求体安全解析等纯函数。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - 导出：`now()`、`iso()`、`minutes()`、`sleep()`、`hash(input)`（FNV-1a 变体生成 64 位十六进制摘要）、`uuid()`、`MockError` 类、`paginate(rows, query)`、`asRecord(body)`、`MockRequest` 与 `RouteResult` 类型。
- **实现逻辑与关键算法**：`paginate` 将 `page` 钳制为 `>= 1`、`size` 钳制在 `[1, 100]`（默认 20）；`asRecord` 确保非数组对象才作为键值对象返回，避免运行时类型异常。
- **边界、容错与依赖关系**：`uuid()` 在不支持 `crypto.randomUUID` 的环境下自动降级为随机十六进制字符串。被全部 `mock/*` 模块复用。

### 实验/Front-end/judge-front/src/api/mock/data.ts

- **文件定位与行数**：Mock 内存数据库与核心领域模型（477 行），维护用户、会话、题目版本、试卷、考试、提交与审计日志，并承载核心状态机与权限校验。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - 内存集合：`users`（5 个预设账号）、`problems`、`papers`、`exams`（3 场不同状态考试）、`examRecords`、`submissions`（Map）、`audits`。
  - 关键函数：`setSessionUserId()`、`currentUser()`、`requireRole()`、`findProblem()`、`findVersion()`、`readyVersion()`、`examStateOf()`、`publishCheck()`、`tickValidation()` 及各 `to*` DTO 转换器。
- **实现逻辑与关键算法**：
  - **会话持久化**：使用 `localStorage` 键 `judge.mock.session` 保存当前登录用户 ID；`currentUser()` 校验存在性与 `status !== 'DISABLED'`（分别抛出 `401 UNAUTHENTICATED` / `ACCOUNT_DISABLED`），`requireRole()` 校验角色权限（抛出 `403 FORBIDDEN`）。
  - **考试动态状态机 `examStateOf(e)`**：`DRAFT`/`CANCELED`/`CLOSED` 直接返回；否则按当前时间 `now()` 与 `startAt`/`endAt` 及 `gradesPublishedAt` 推导 `SCHEDULED` → `RUNNING` → `GRADING` → `CLOSED`。
  - **发布前置校验 `publishCheck(exam)`**：检查试卷非空、题目版本均为 `READY`、分值 `> 0`、考生名单非空、时间合法且时长 `<= 8` 小时。
  - **异步校验推进 `tickValidation()`**：扫描 `status === 'VALIDATING'` 且持续超过 4 秒的版本，自动转 `READY`、计算 `contentHash` 并将关联校验提交置为 `FINISHED/AC`。
- **边界、容错与依赖关系**：所有资源查找函数（`findProblem`/`findVersion`/`findExam`）在缺失时统一抛出 `404 RESOURCE_NOT_FOUND`。被 `seed.ts`、`judge.ts` 及三个 `handlers-*.ts` 依赖。

### 实验/Front-end/judge-front/src/api/mock/seed.ts

- **文件定位与行数**：Mock 初始题库与常量种子模块（246 行），提供默认资源限制、4 道示例题目及测试点构造器。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - 导出：`DEFAULT_LIMITS`（1000ms CPU / 3000ms Wall / 256MB / 1MB）、`DEFAULT_ENV_DIGEST`、`makeCase(ordinal, isSample, input, expected)`、`createInitialProblems()`。
- **实现逻辑与关键算法**：内置 1001（两数之和，含 v1 `READY` 与 v2 `DRAFT`）、1002（区间求和）、1003（最长上升子序列）、1004（序列最大值，考试专用私有题），每道题含 Markdown 题面、样例与隐藏测试点，通过 `makeCase` 自动计算字节数与哈希。
- **边界、容错与依赖关系**：被 `data.ts` 导入以初始化 `problems` 数组。

### 实验/Front-end/judge-front/src/api/mock/judge.ts

- **文件定位与行数**：浏览器端演示判题器与详情/成绩聚合器（464 行），模拟真实沙箱阶段推进、多语言静态/特征判定与权限裁剪。
- **Props / Emits / Slots / 内部状态或导出接口**：
  - 导出：`judgeTimeline(ms)`、`judgeSource(...)`、`submissionDetail(s, viewer)`、`gradeSummary(exam)`、`ensureSeededSubmissions()`、`MockJudgeOutcome`。
- **实现逻辑与关键算法**：
  - **时间轴推进 `judgeTimeline(ms)`**：`0–1.2s` `QUEUED` → `1.2–2.6s` `COMPILING` → `2.6–4.2s` `RUNNING` → `4.2–5s` `REPORTING` → `>= 5s` `FINISHED`。
  - **演示判题器 `judgeSource()`**：依次执行空代码/语言语法检查（`CE` 与截断编译日志）、人工故障关键字与死循环/大内存/除零/无限输出检测（`SYSTEM_ERROR`/`TLE`/`MLE`/`RE`/`OLE`）、以及按题号 `1001`–`1004` 的算法特征判定（如 1001 检查 `long long` 溢出、1002 检查前缀和、1003 检查 `O(n log n)` 二分）。
  - **详情裁剪 `submissionDetail(s, viewer)`**：非本人且非教管人员抛出 `404`；当 `contextType === 'EXAM' && viewer.role === 'STUDENT'` 时强制 `hideDetails = true`，置空 `cases`、`totalCaseCount=0`、`verdictReason=null`；学生视角额外隐藏 `workerId`、`leaseUntil`、`infraErrorCode`。
  - **成绩汇总 `gradeSummary(exam)`**：遍历考生与试卷题目统计得分（`AC` 计满分），并收集未完成提交或 `FAILED` 提交作为 `blockers`（最多 6 条）。
- **边界、容错与依赖关系**：`ensureSeededSubmissions()` 使用 `seeded` 守卫防止重复注入 8 条预设提交（含 `5007` 模拟 `FAILED` 供管理员恢复演示）。被 `index.ts` 与三个路由处理器调用。

### 实验/Front-end/judge-front/src/api/mock/handlers-student.ts

- **文件定位与行数**：学生与通用端 Mock 路由处理器（427 行），实现认证、题库浏览、幂等提交、提交列表/详情、考试入场与成绩查询。
- **Props / Emits / Slots / 内部状态或导出接口**：导出 `handleStudentRoute(method, seg, query, body, headers): RouteResult`。
- **实现逻辑与关键算法**：
  - **认证**：`POST /auth/login` 校验用户名密码与非 `DISABLED` 状态后写入会话；`POST /auth/logout` 清空会话；`GET /me` 返回用户信息与 `serverTime`。
  - **题库**：`GET /problems` 仅返回 `PUBLIC` + `ACTIVE` + `READY` 题目（非学生可额外见本人 `PRIVATE` 题目）；`GET /problems/:id` 校验版本就绪与私有题权限。
  - **提交 `POST /submissions`**：强制校验 `Idempotency-Key`、非空源码、64KB 上限与语言合法性；比对 `requestHash`（同键同载荷幂等返回，同键异载荷抛 `409 IDEMPOTENCY_CONFLICT`）；考试提交校验考生名单、考试 `RUNNING` 状态、允许语言与试卷包含关系；校验用户未完成提交数 `< 3`（超限抛 `429 USER_QUOTA_EXCEEDED` 并附 `retryAfterMs: 2000`）；首次考试提交自动补记 `examRecords`。
  - **考试与成绩**：`GET /exams/:id` 在开考前对学生隐藏 `problems` 列表；`POST /exams/:id/enter` 仅允许 `RUNNING` 状态且在名单内的考生进入；`GET /exams/:id/my-grade` 在成绩未发布时返回 `published: false, items: [], totalScore: null`。
- **边界、容错与依赖关系**：学生访问他人提交或未开考私有考试均返回 `404` 避免信息泄露。被 `handlers.ts` 调用。

### 实验/Front-end/judge-front/src/api/mock/handlers-teacher.ts

- **文件定位与行数**：教师端 Mock 路由处理器（555 行），涵盖题目版本管理、测试点上传、异步校验触发、组卷封存、考试编排与成绩发布。
- **Props / Emits / Slots / 内部状态或导出接口**：导出 `handleTeacherRoute(method, seg, query, body): RouteResult`。
- **实现逻辑与关键算法**：
  - **题目与版本**：`PUT /problem-versions/:id` 校验 `VALIDATING`/`READY` 状态锁定与 `revision` 乐观锁（不匹配抛 `409 STALE_REVISION`），并校验 `RunLimits` 合法区间及 `wallLimitMs >= timeLimitMs`。
  - **测试点与校验**：`POST /problem-versions/:id/cases` 仅允许 `DRAFT` 版本，校验序号 `1–10` 与单文件 `<= 1 MB`；`POST /problem-versions/:id/validate` 要求至少 1 个公开样例与 1 个隐藏点及非空参考程序，置状态为 `VALIDATING` 并创建 `VALIDATION` 提交。
  - **组卷 `PUT /papers/:id/items`**：校验未封存（`PAPER_SEALED`）、`revision` 乐观锁、题数 `1–MAX_PAPER_ITEMS`、版本均为 `READY`、同题不重复、单题 `(0, 1000]` 与总分 `<= 10000`。
  - **考试全周期**：`PUT /exams/:id/members` 仅允许 `DRAFT` 修改名单；`POST /exams/:id/publish` 校验 `publishCheck` 后置 `SCHEDULED` 并封存试卷；`POST /exams/:id/cancel` 校验 `now() < exam.startAt`（已开考抛 `409 EXAM_STARTED`）及取消原因；`POST /exams/:id/grades/publish` 校验 `GRADING` 状态且 `blockers.length === 0`（否则抛 `409 GRADES_BLOCKED`），随后写回 `examRecords` 总分并将考试置为 `CLOSED`。
- **边界、容错与依赖关系**：所有教师接口均通过 `requireRole('TEACHER', 'ADMIN')` 鉴权，并校验资源归属（管理员可越权）。被 `handlers.ts` 调用。

### 实验/Front-end/judge-front/src/api/mock/handlers-admin.ts

- **文件定位与行数**：管理员端 Mock 路由处理器（156 行），负责账户管理、全局评测任务监控、人工恢复与审计日志查询。
- **Props / Emits / Slots / 内部状态或导出接口**：导出 `handleAdminRoute(method, seg, query, body, headers): RouteResult`。
- **实现逻辑与关键算法**：
  - **用户管理**：`GET /admin/users` 分页返回用户；`POST /admin/users` 校验用户名长度（3–64）、密码长度（`>= MIN_PASSWORD_LENGTH`）及唯一性（`409 USERNAME_TAKEN`）；`PATCH /admin/users/:id/status` 禁止管理员停用自身（`409 CANNOT_DISABLE_SELF`）并记录审计日志。
  - **评测运维与恢复**：`GET /admin/judge/tasks` 聚合所有提交的最新 Attempt 租约与状态；`POST /admin/submissions/:id/recover` 支持 `Idempotency-Key` 幂等重放（返回 `alreadyRecovered: true`），并严格拦截 `VALIDATION` 提交、已 `CLOSED` 考试提交、非 `FAILED` 状态提交及空恢复原因，通过后重置为 `QUEUED` 并写入 `SUBMISSION_RECOVERED` 审计日志。
  - **审计日志**：`GET /admin/audit` 分页返回全局审计记录。
- **边界、容错与依赖关系**：全部路由强制 `requireRole('ADMIN')`；`recoveredKeys` Map 保证人工恢复接口幂等性。被 `handlers.ts` 调用。
