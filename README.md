# 在线编程评测与考试平台 · Go 后端

依据《在线编程评测与考试平台：系统分析与设计（Go 后端设计基线）》实现的后端工程，采用 **Go 模块化单体 + MySQL Outbox + RabbitMQ + 独立 Go Worker** 架构。

## 目录结构

```text
Back-end/
├── .github/workflows/ci.yml      # GitHub Actions 格式检查、静态分析、单测与集成冒烟
├── Makefile                      # 根目录常用构建与测试快捷命令
└── judge-backend/                # Go 模块主目录
    ├── cmd/
    │   ├── api/                  # 主应用独立入口（公开 REST + 内部接口 + Outbox/Recovery）
    │   ├── worker/               # 评测执行器独立入口（有界槽位 + SandboxAdapter）
    │   └── server/               # 一体化开发联调入口（支持 EMBED_WORKER=true）
    ├── internal/
    │   ├── bootstrap/            # 配置加载、依赖注入组装与优雅停机
    │   ├── protocol/             # 枚举、统一错误映射与内部通信协议 DTO
    │   ├── platform/             # MySQL、RabbitMQ、内容寻址制品库与结构化日志/审计
    │   ├── identity/             # 登录、服务端会话与账户管理
    │   ├── problem/              # 题库、不可变版本、测试点存储与参考代码校验
    │   ├── exam/                 # 试卷封存、考试状态机、限时准入与成绩汇总发布
    │   ├── submission/           # 提交幂等、配额串行守卫、对象级授权查询与 Outbox 投递
    │   ├── judge/                # 租约领取、心跳续期、Fencing 结果回写与故障自动恢复
    │   └── worker/               # 队列消费槽位控制、评测编排、输出比对与沙箱适配
    ├── migrations/               # MySQL 8.4 初始化 Schema 脚本
    ├── tests/integration/        # 真实 MySQL + RabbitMQ 集成测试
    └── docs/                     # 后端框架与各子模块设计报告
```

## 常用命令

在仓库根目录执行：

```bash
make fmt               # 格式化 Go 源码
make vet               # Go 静态检查
make test              # 单元测试（开启 -race 竞态检测）
make build             # 编译 bin/api、bin/worker、bin/server
make test-integration  # 运行集成冒烟测试（需配置数据库连接与消息队列地址）
```

## 分支与协作约定

- `main`：稳定主干分支，仅合入通过 CI 的阶段性可工作增量。
- `dev`：日常开发集成分支，各模块成员从 `dev` 切出功能分支并通过 Pull Request 合并。
