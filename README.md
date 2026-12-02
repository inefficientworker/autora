# autora

Oracle Cloud Infrastructure (OCI) 定时开机 Telegram Bot 守护进程（纯 Go 实现，无 CGO 依赖）。

## 功能特性

- **交互式 Telegram 向导 (`/new`)**：通过消息内可点击命令链接选择 OCI Profile、实例规格预设/自定义、可用区（支持全 AD 轮询）、自动发现 Subnet 与兼容系统镜像（优先展示最新 Ubuntu ）、SSH 公钥、定时策略（固定间隔 + 随机抖动 / 5 段 Cron / 起止时间 / 最大尝试次数）。
- **多任务并发调度**：每个活跃任务独立 goroutine 运行，任务状态通过 SQLite (`modernc.org/sqlite`) 持久化，进程重启后自动恢复。
- **静默失败重试，成功即时通知**：任何 OCI 报错仅记录 `last_error` 与 `slog.Warn` 日志并静默等待下一次执行；开机成功后立即轮询 VNIC 获取公网/私网 IP 并发送 Telegram 通知，同时自动停止任务。
- **多 OCI Profile 支持**：支持引用 `~/.oci/config` 或在 JSON 中直接内联凭证；支持 `/profiles` 连通性测试及 `/list` 任务详情页（暂停/恢复、立即尝试、克隆、删除）。
- **单一二进制运行，不动态依赖运行库**：Go 编写，纯 Go 实现 SQLite，云原生，随处运行。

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

## 配置

### 获取 OCI 配置

打开 https://cloud.oracle.com/identity/domains/my-profile/auth-tokens 点击“添加 API 密钥”。

选择“生成密钥对”，并下载私钥。

把配置信息复制下来，保存到 `~/.oci/config`。编辑此文件，把 `key_file` 指向密钥所在路径。

### 创建 Telegram bot API

访问 [BotFather](https://t.me/BotFather)，打开交互式面板创建 bot，保存 API 密钥信息。

### 安装 autora

连接至服务器。

未安装前先准备环境：

```shell
useradd --system --no-create-home --shell /usr/sbin/nologin autora
mkdir -p /etc/autora /var/lib/autora
chown autora:autora /var/lib/autora
chmod 0750 /var/lib/autora
```

准备 systemd：

```shell
install -m 0644 autora.service /etc/systemd/system/autora.service
systemctl daemon-reload
systemctl enable autora
```

安装 autora

```shell
install -m 0755 autora /usr/local/bin/autora
```

编辑 `/etc/autora`，最小可用配置：

```json
{
  "telegram": {
    "token": "telegram bot token",
    "allowed_user_ids": [
      114514
    ]
  },
  "profiles": {
    "default-oci": {
      "config_file": "/home/autora/.oci/config",
      "profile_name": "DEFAULT",
      "default_ssh_authorized_keys": "/home/autora/.ssh/ssh.pub"
    }
  }
}
```

完整配置见 [示例](./config.example.json)。

## 开发与测试

```bash
make test
make vet
```
