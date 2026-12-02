# autora

Oracle Cloud Infrastructure (OCI) 定时开机 Telegram Bot 守护进程（纯 Go 实现，无 CGO 依赖）。

## 功能特性

- **交互式 Telegram 向导 (`/new`)**：通过消息内可点击命令链接选择 OCI Profile、实例规格预设/自定义、可用区（支持全 AD 轮询）、自动发现 Subnet 与兼容系统镜像（优先展示最新 Ubuntu / Oracle Linux）、SSH 公钥、定时策略（固定间隔 + 随机抖动 / 5 段 Cron / 起止时间 / 最大尝试次数）。
- **多任务并发调度**：每个活跃任务独立 goroutine 运行，任务状态通过 SQLite (`modernc.org/sqlite`) 持久化，进程重启后自动恢复。
- **静默失败重试，成功即时通知**：任何 OCI 报错仅记录 `last_error` 与 `slog.Warn` 日志并静默等待下一次执行；开机成功后立即轮询 VNIC 获取公网/私网 IP 并发送 Telegram 通知，同时自动停止任务。
- **多 OCI Profile 支持**：支持引用 `~/.oci/config` 或在 JSON 中直接内联凭证；支持 `/profiles` 连通性测试及 `/list` 任务详情页（暂停/恢复、立即尝试、克隆、删除）。

## 快速开始

```bash
cp config.example.json config.json
# 编辑 config.json 填入 Telegram Token、AllowedUserIDs 与 OCI Profile

make build
./autora -config config.json
```

## systemd 部署

- **系统级部署（默认）**：
  ```bash
  make build
  sudo ./deploy/install.sh
  sudo vim /etc/autora/config.json
  sudo systemctl enable --now autora
  ```
- **用户级部署**：
  ```bash
  make build
  ./deploy/install.sh --user
  vim ~/.config/autora/config.json
  systemctl --user enable --now autora
  ```

## 开发与测试

```bash
make test
make vet
```
