# 袖蝶 Helico 插件

[Helico](https://github.com/run-bigpig/helico) 的原生 Go 插件和共享 SDK。

| 插件 | 源码 |
| --- | --- |
| GitHub Issues | [plugins/github](plugins/github) |
| Jira | [plugins/jira](plugins/jira) |
| Linear | [plugins/linear](plugins/linear) |
| 飞书项目 / Meegle | [plugins/meegle](plugins/meegle) |
| PingCode | [plugins/pingcode](plugins/pingcode) |
| 禅道 | [plugins/zentao](plugins/zentao) |

插件安装包见 [本仓库的 Releases](https://github.com/run-bigpig/helico-plugins/releases)。

## 发布插件

更新 `plugins/<插件>/manifest.json` 的版本后，推送对应的 `<插件>-vX.Y.Z` 标签，例如 `github-v1.2.3`。GitHub Actions 会为 Windows、Linux 和 macOS 生成 ZIP 和 `SHA256SUMS`，再创建 Release。手动运行工作流可以验证打包。

历史插件安装包也保留在 [本仓库的 Releases](https://github.com/run-bigpig/helico-plugins/releases)。
