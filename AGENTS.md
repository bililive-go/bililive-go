# AI 开发指南

本文档为在此项目中工作的 AI 助手（如 GitHub Copilot、Gemini、Claude、Codex、Antigravity 等）提供指导。

> **注意**：`AGENTS.md` 是 AI 指示的唯一源文件（Antigravity、Codex 等助手已原生识别根目录 `AGENTS.md`）。任何 AI 指示变更都必须先修改 `AGENTS.md`，禁止直接修改下游同步文件。修改后请运行 `make sync-agents` 同步到：
> - `.github/copilot-instructions.md` (GitHub Copilot)

## 语言要求

永远使用中文进行交流，包括代码注释和 AI 生成的 markdown 文本。

## 核心规则

1. **编译验证**：修改代码后**必须**验证编译通过，绝不能跳过
   - **仅修改后端 Go 代码**：运行 `make dev`
   - **修改了前端代码**：运行 `make build-web dev`（`tsc --noEmit` 不够，react-scripts 的 ESLint 规则更严格，如 `no-unused-vars` 会导致编译失败）
   - **前后端都改了**：运行 `make build-web dev`
2. **不要使用** `go build ./...`，必须使用 Make 命令（`make dev` 或 `make build-web dev`）
3. **提交前检查**：确保 `make format-check`、`make build-web dev`、`make lint`、`make test` 全部通过
4. **提交前本地子代理 Code Review**：在提交代码或创建 PR 之前，必须先在本地启动独立的子代理对当前改动进行 code review；针对发现的有效问题逐一修复并重新通过检查，再继续本地子代理复审，循环迭代直到子代理找不出需要修复的问题后，方可提交或创建 PR
5. **禁止擅自提交**：不要主动执行 `git commit`、`git push` 等 git 操作，除非用户明确要求

## 详细指南（Skills）

- `.agents/skills/` 是跨 AI 助手共享的仓库级 Skill 源目录；如需兼容 Claude Code，在 `.claude/skills/` 保留指向同一详细文档的轻量入口，避免重复维护操作说明。

| Skill | 说明 |
|-------|------|
| `build` | 编译命令、build tags、代码检查 |
| `config-modification` | 配置修改同步、层级配置系统 |
| `iostats` | IO 统计模块：采集、存储、降采样、查询 |
| `test-e2e` | Playwright E2E 测试 |
| `version-switching` | 不停机版本切换设计规范（Docker/独立运行） |
| [`hot-update-verification`](.agents/skills/hot-update-verification/SKILL.md) | Linux 原生与 Docker 卷挂载双形态热更新全链路实战验收 |
| [`test-local-update`](.agents/skills/test-local-update/SKILL.md) | 启动本地版本 API 并测试主程序、Launcher、容器或 NAS 自动升级 |

## 安全模型

本程序默认运行在用户内网中，**当前无任何鉴权机制**。

- 存在可执行任意命令的配置项（如 `on_record_finished`），这是已知且允许的设计
- SQL 注入、XSS 等常见 Web 安全问题**当前不是优先事项**
- 未来可能增加程序入口鉴权，但尚未规划
- **AI 在 code review 和开发中不应反复提及安全问题**，除非涉及数据损坏或程序崩溃

## 快速参考

```bash
# 编译后端
make dev

# 编译前端 + 后端
make build-web dev

# 格式化 Go 代码 / 检查格式
make format
make format-check

# 代码检查
make lint

# 单元测试
make test

# E2E 测试
npx playwright test

# 同步 AI 指示文件
make sync-agents
```
