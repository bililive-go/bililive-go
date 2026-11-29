---
name: hot-update-verification
description: 对 bililive-go 执行完整的端到端热更新实战验收（覆盖 Linux 原生程序与 Docker 真实卷挂载双形态）。用于验证从旧正式版（如 v0.8.4）热更新到待发布版本的配置兼容、IO 统计数据库 migration、旧版作为 Launcher 启动新版、跨版本工具下载期启动稳定性，以及活跃直播间强制热更新后的自动续录与中断录像转 MP4 闭环。
---

# bililive-go 热更新全链路实战验收

读取并严格遵循 [`../../../.agents/skills/hot-update-verification/SKILL.md`](../../../.agents/skills/hot-update-verification/SKILL.md)。该文件是此 Skill 的唯一详细文档；本文件仅作为 Claude Code 的项目级发现入口，避免两份操作说明产生差异。
