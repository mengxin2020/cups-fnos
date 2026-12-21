# CUPS 打印中心 · 飞牛 fnOS 原生应用

基于 [hanxi/cups-web](https://github.com/hanxi/cups-web) 的思路重做的飞牛 fnOS 应用。目标是把打印服务做成"装完就能用"的 NAS 应用，而不是让用户自己折腾容器。

## 和上游版本的区别

| 项目 | 上游 cups-web | 本应用 |
| --- | --- | --- |
| 部署方式 | Docker 容器 / 二进制 | fnOS 原生 FPK，无 Docker |
| 前端 | Vue 3 + Vite + Nuxt UI | 原生 HTML / CSS / JS，随 Go 二进制内嵌 |
| 用户系统 | admin/user、会话、CSRF、OIDC、Passkey | 单一访问密码（安装时设置，PBKDF2-SHA256 存储） |
| API 密钥 | 支持 Bearer / X-API-Key | 全部移除 |
| 驱动 | 大量预装 + Web 驱动管理 + 厂商驱动 | 仅 apt 基础组件：cups、cups-client、cups-filters |
| CUPS | 容器内源码编译 | 安装时 apt 安装到系统 |
| 安装进度 | 无 | 临时进度页（端口 1181）+ 应用内进度记录 |
| 安装顺序 | 容器启动即完成 | CUPS 安装并确认可用后，才继续完成应用安装 |
| 卸载 | 删除容器 | 可选一并 `apt purge` CUPS 及组件 |
| Web 样式 | Nuxt UI 风格 | 全新侧边栏 + 卡片式中文界面 |

## 功能

- 上传 PDF、JPG、PNG、文本 / Markdown，直接打印
- Office 文件：若系统装有 LibreOffice（可在安装向导额外 apt 包中填写 `libreoffice-writer`），自动转 PDF
- 份数、纸张、单双面、彩色/黑白、方向、页码范围、适应纸张
- 打印机状态读取：空闲/打印中/停用、是否接受任务、当前任务数
- 墨量/碳粉读取：通过 IPP `marker-levels` / `printer-supply-level`（需打印机或驱动支持，并安装 `ipptool`）；不支持时显示明确说明
- 打印机列表、设默认、删除、添加网络/USB 打印机（`ipp://` / `ipps://` / `lpd://` / `usb://`）、打印测试页
- 驱动管理：按需 apt 安装常用驱动（HP、Epson、Brother、Gutenprint、foo2zjs、PDF 虚拟打印机等），并支持手动上传 `PPD` / `PPD.GZ` / `DEB` / `ZIP` 驱动文件；ZIP 会自动递归解压并安装其中的 DEB / PPD（例如华为 PixLab 系列官方驱动包），白名单 + 受限 root 助手，带实时安装进度
- 打印记录直接显示在「立即打印」页下方，不再单独占用侧栏入口
- 任务队列查看与取消
- 打印记录与 PDF 预览
- 安装进度与运行日志查看

## 文件结构

```
.
├── manifest                 # 应用清单
├── ICON.PNG / ICON_256.PNG  # 应用图标
├── app/                     # 安装后的 target（TRIM_APPDEST）
│   ├── bin/                 # 编译好的 Go 二进制（构建时生成）
│   └── ui/                  # 桌面入口配置与图标
├── cmd/                     # 生命周期脚本
│   ├── main                 # start / stop / status
│   ├── install_init / install_callback
│   ├── uninstall_init / uninstall_callback
│   ├── upgrade_init / upgrade_callback
│   └── config_init / config_callback
├── config/                  # privilege / resource
├── wizard/                  # install / uninstall / config
├── src/                     # Go 源码与内嵌 Web 页面
│   ├── *.go
│   └── web/
├── tools/make_icons.py      # 图标生成脚本
└── build.sh                 # 构建 x86 / arm 两个 FPK
```

## 构建

需要 Go 1.24+ 和 GNU tar / md5sum：

```bash
chmod +x build.sh
./build.sh
```

输出：

```
dist/cups-print-x86.fpk
dist/cups-print-arm.fpk
```

两个包分别声明 `platform=x86` / `platform=arm`，`manifest.checksum` 会自动写入 `app.tgz` 的 MD5。

如果只想重新生成图标：

```bash
python tools/make_icons.py
```

## 安装

预构建安装包可直接从 [Releases 页面](https://github.com/mengxin2020/cups-fnos/releases) 下载 `cups-print-x86.fpk` / `cups-print-arm.fpk`。

1. 在飞牛 NAS 的应用中心选择"手动安装"，上传对应架构的 `.fpk`。
2. 安装向导**必须设置访问密码**（留空会导致安装失败）；所有页面与接口需登录后使用，会话 7 天有效，密码可在应用「系统与日志」页面修改。
3. 安装向导可填写额外 apt 包（留空表示不装任何多余驱动）。
4. 安装期间浏览器打开 `http://<NAS IP>:1181` 可看到 apt 实时进度。
5. CUPS 安装完成并确认 `lpstat -r` 可用后，打印中心才会继续安装完成。
6. 安装结束后从应用中心打开应用（默认端口 1180），输入访问密码登录。

也可以通过命令行：

```bash
appcenter-cli install-fpk dist/cups-print-x86.fpk
appcenter-cli start cups-print
```

## 卸载

应用中心的卸载向导提供两个选项：

- **同时卸载 CUPS 及打印组件**（默认开启）：执行 `apt-get purge` + `autoremove`，CUPS 一并移除。若 NAS 上其他应用依赖 CUPS，请关闭此项。
- **保留打印记录与上传文件**（默认关闭）：关闭时清理应用数据目录。

## 说明与限制

- 安装时必须设置访问密码（PBKDF2-SHA256 加盐哈希存储，明文仅短暂存在于数据目录并即刻删除）；登录会话为 HttpOnly Cookie，7 天有效，修改密码会使其他会话失效。安装期的 1181 进度页为临时页（仅显示 apt 进度），安装完成后自动关闭。
- 升级安装时向导密码留空表示保持原密码不变；卸载应用并清理数据目录后密码随之删除。
- 尽管有密码鉴权，驱动上传安装仍涉及以 root 执行 DEB 包内脚本，请勿将 1180 端口暴露到公网或不可信网络，并使用强密码。
- 安装阶段需要 NAS 能访问 Debian/Ubuntu apt 软件源；离线环境请提前配置本地源或自行预装依赖。
- 应用进程以专用用户 `cupsprint` 运行，`lp`/`lpadmin` 权限通过 `config/privilege` 的 `join-groups` 和安装脚本授权。
- 文本转 PDF 使用内置 Latin 字体，中文文本建议转换为 PDF 或 Office 后再打印。
- 安装期的 1181 端口只在 `install_callback` 执行期间临时存在，安装完成后自动关闭。
- 驱动安装通过 `/etc/sudoers.d/cups-print` 授权应用用户执行 `app/bin/driver-helper`，助手内部只接受白名单包名，或安装用户上传的 `PPD / PPD.GZ / DEB`；`ZIP` 由应用侧递归解压后逐个调用助手。助手强制校验驱动文件必须位于应用数据目录 `var/uploads/drivers` 内（含符号链接解析），防止借助 sudo 复制系统敏感文件；`DEB` 仍会以 root 执行包内安装脚本，请只上传可信文件。卸载应用时会自动删除该授权文件。
- 用户授权目录实时查询仅信任来自 fnOS 网关 Unix socket 的请求（网关注入的 `X-Trim-Userid`）；直连 TCP 端口的请求可伪造该头，一律回退到环境变量配置的目录。

## 移动端

Web 界面已适配手机：窄屏下隐藏侧栏、启用底部标签导航，表单改为单列，输入框字号 16px 避免 iOS 缩放，表格可横向滑动，预览与日志区域自适应高度。

## 来源与许可

- 本项目采用 [MIT License](LICENSE) 开源，可自由使用、修改与分发。
- 思路参考 [hanxi/cups-web](https://github.com/hanxi/cups-web)（MIT）。
- 本项目的 Go 服务、Web 界面与 FPK 打包脚本为重新实现。
