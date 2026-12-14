# Catbox Batch Manager v3.3.0

面向 SillyTavern 角色卡插图的 Windows 批量上传与分类管理工具。Go 标准库 + 内嵌 HTML 界面，无 Python、Node.js 或额外运行时依赖。

## 使用

1. 双击 `CatboxBatchManager.exe`，软件在本机启动，并自动打开默认浏览器中的操作界面。
2. 在 [Catbox 账户](https://catbox.moe/user/login.php) 中复制 Userhash，粘贴到软件。每次启动须填写，**不允许匿名上传**。
3. 点击「选择文件夹」，使用 Windows 原生目录选择器选择总目录。也可以粘贴完整路径后点击「扫描 / 恢复」。新版启动时会显示独立的 Catbox 拖拽小窗口；从资源管理器将单张或多张图片、单个或多个文件夹直接拖到该窗口，自动扫描。小窗口可以关闭，点击浏览器中的「打开拖拽窗口」重新显示。
4. 检查分类列表，按需批量选择图片修改分类。建议先上传一张并在 Catbox 账户确认，再开始全部上传。
5. 选择 1–3 并发（默认 2），开始上传。暂停会等待正在进行的请求结束；重新扫描同一目录会保留成功的上传记录（文件大小、修改时间未变时）。
6. 自动导出至角色总目录下 `_catbox_exports`。界面可直接复制图链或宏。「退出软件」会停止本地服务。

```text
月见璃/
├── 平时/
│   ├── 15-44-20-2940195053.png
│   └── 16-06-49-39453626.png
├── 娇羞/
│   └── random.png
└── 不高兴/
    └── image.png
```

分类来自图片直接所在的文件夹，不依赖文件名。同一角色目录内同名分类合并；不同角色总目录分别保存任务。只扫描图片文件，不跟随符号链接。请避免分类名包含花括号、冒号、换行（会干扰酒馆宏格式）。

## v3.2：修复文件夹选择与原生拖拽

- 不再调用 PowerShell 或 .NET，使用 Windows IFileOpenDialog 原生文件夹选择器，弹窗由置顶的原生拖拽窗口拥有。
- 拖拽直接读取原始文件路径，既不会复制图片，也不会移动或修改图片。请拖到独立小窗口，而非浏览器标签页（浏览器无法提供真实本地路径）。请以普通权限运行软件，避免资源管理器与程序权限级别不同导致拖拽被系统拦截。
- 多选图片、目录及嵌套子目录均可导入；每张图片仍取直接父文件夹名作为分类。同一任务根目录内的后续拖拽追加，重复文件自动去重；超出当前根目录的拖拽建立新任务，原任务记录保留。不同磁盘的路径请分批导入。
- 与 v3.1 使用相同的本地记录目录；相同任务根目录下已上传的文件自动复用历史结果。部分导入不会删除该根目录未选中的历史记录。

## 输出格式（v3.3）

在「图链输出格式」下拉框选择以下任意格式，结果预览、表格结果、复制当前格式及复制选中图片都会同步切换，无需重新上传。双击表格行可复制该行的当前格式；点击图链文字仍会打开原图。预览和批量复制可选择全部成功图片、当前分类或选中图片。

| 格式 | 示例 |
|---|---|
| 仅图链 | `https://files.catbox.moe/abc123.png` |
| 仅图片 ID | `abc123` |
| 分类 + 图链 | `平时 https://files.catbox.moe/abc123.png` |
| 分类 + ID | `平时abc123` |
| 仅分类名称 | `平时` |

仅分类名称模式按首次出现顺序去重，每个成功上传的分类只输出一行；可沿用全部成功图片、当前分类或选中图片的范围，无需重新上传。导出时新增 `category_names.txt`（共 12 个文件）。

ID 保留 Catbox 返回的完整字母数字标识，不含域名或扩展名。分类与图链之间使用一个空格，分类与 ID 直接拼接。

## 导出

| 文件 | 内容 |
|---|---|
| grouped_links.txt | 分类和完整图链 |
| sillytavern_macros.txt | 如 `平时:{{平时abc123::平时def456}}` |
| illustration_mapping.json | 插图标识到完整图链的映射 |
| categories.json | 分类、标识、图链、原始文件名和相对路径 |
| mapping.json | 当前目录的上传记录 |
| mapping.csv | UTF-8 BOM CSV，便于 Excel 查看 |
| mapping.txt | 原文件名与图链 |
| links.txt | 全部成功图链 |
| ids.txt | 仅图片 ID |
| category_links.txt | 每行分类 + 完整图链 |
| category_ids.txt | 每行分类 + ID |
| category_names.txt | 仅成功图片的分类名称，每类一行、去重 |

JSON 是通用映射格式，未针对现有第三方插图插件的导入 schema 定制。宏仍需配合对应标识与图链映射使用。

## 账户、安全与恢复

- Userhash 仅保留在运行时内存，用于官方 HTTPS API 请求；不会写入任务 JSON 或导出。任务记录保存 Userhash 的 SHA-256 指纹以避免不同账户的图链混用。关闭软件后需要重新输入。
- 任务保存在系统用户配置目录下 `CatboxBatchManager/projects`，以角色总目录为键。Windows 通常为 `%APPDATA%\CatboxBatchManager\projects`。不要把该目录公开发布；记录包括本地路径、图链与账户指纹。
- 选择目录并点击上传才会向 Catbox 发起请求；上传文件会产生公开访问的链接。遵守 [Catbox 使用规则](https://catbox.moe/faq.php)。
- 对 HTTP 429 遵照 Retry-After 共享退避；其他失败记录错误供手动重试。若网络断开时服务器可能已接收图片，请先检查账户，避免重复上传。
- 单文件 200 MB，GIF 20 MB。上限来自 Catbox 规则。只上传图片；默认 2 并发。
- 本地界面仅监听 127.0.0.1 随机端口，使用随机会话令牌校验，拒绝跨源 API 请求，不使用外部 JS 或遥测。默认浏览器用于显示界面，上传在本地 Go 程序中执行。
- Windows EXE 未进行代码签名，Windows 可能显示未知发布者提示；可从源码自行构建。

## 构建

Go 1.23+，无需第三方依赖：

```powershell
go test ./...
go build -trimpath -ldflags="-s -w -H=windowsgui" -o CatboxBatchManager.exe .
```

GitHub Actions 会在 main/master 推送、PR 或手动运行时构建 Windows x64 EXE。打版本标签（如 `v3.3.0`）会同时发布到 Releases。下载 Actions artifact 后解压即可运行。

官方 API：[catbox.moe/tools.php](https://catbox.moe/tools.php)
