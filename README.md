# PicSqueeze 瞬压 1.1.0

Windows 11 本地 JPG / PNG 批量压缩工具。单文件便携 EXE，无需安装；所有图片都在本机处理，不上传网络。

1.1.0 新增 GPU JPEG 加速：

- **NVIDIA NVJPEG**：JPG 解码与编码均可走 GPU（RTX 4090 实测验证）。
- **Intel oneVPL / Quick Sync**：JPG **编码**走 GPU；解码仍用 CPU。使用 Intel 官方 oneVPL CPU 参考实现验证了 API 流程；无 Intel 核显的测试机（i9-14900KF）无法实测 Quick Sync 硬件性能。
- **PNG 始终在 CPU 上无损压缩**，不占 GPU。

没有 GPU、驱动不可用、GPU 会话忙或图片不满足条件时，同一张图自动回退 CPU。

## 界面预览

**批量压缩完成**（实时展示节省空间、吞吐速度与逐张体积变化，支持 GPU 加速与照片型 PNG 智能转 JPG）：

![PicSqueeze 批量压缩完成界面](docs/screenshots/batch-done.png)

**并排画质对比预览**（直接加载实际压缩输出文件，支持同步缩放/平移与实时调节画质）：

![PicSqueeze 并排画质对比预览](docs/screenshots/preview-compare.png)

<details>
<summary>查看初始主界面（拖入即压）</summary>

![PicSqueeze 初始主界面](docs/screenshots/home.png)

</details>

## 快速开始

1. 双击 `PicSqueeze.exe`。Windows 11 通常已自带 Microsoft Edge WebView2 Runtime；若窗口无法打开，请安装或修复 WebView2 Runtime。
2. 点「添加图片」「添加文件夹」，或把图片 / 文件夹直接拖入窗口。
3. 右侧设置：
   - **JPG 质量**：默认 `82`；90 及以上使用 4:4:4 色度采样。
   - **PNG 压缩**：极速 / 均衡 / 最小体积，三档都**无损**，只影响编码时间与体积。
   - **输出位置**：默认 `图片\PicSqueeze`，可点「更改」。
4. 点「开始压缩」。完成后点任意一行或「查看压缩效果」，在并排对比窗口中检查真实压缩结果：
   - 压缩前 / 压缩后并排对比；
   - 仅看压缩后；
   - 25%–200% 缩放与适应窗口。
5. 单张图片完成后会自动弹出对比预览；多张时显示「压缩完成」横幅和「查看压缩效果」。

## GPU 加速说明

引擎卡片会显示当前 JPEG 后端：

- `JPG：NVIDIA NVJPEG（GPU 加速）`
- `JPG：Intel Quick Sync 编码（oneVPL）`
- `JPG：TurboJPEG SIMD（CPU）`

### NVIDIA NVJPEG

- 内嵌 NVJPEG 12.4 与 CUDA Runtime 12.4；需要支持 CUDA 12.x 的 NVIDIA 驱动。驱动缺失/过旧时自动回退 CPU。
- 路径：NVJPEG 解码 →（必要时 CPU 摆正方向）→ NVJPEG GPU 编码。质量 82 用 4:2:0，90 及以上用 4:4:4。
- 支持旋转、保留 ICC（Go 层把原始 APP2 ICC 块写回 GPU 编码结果）。EXIF/GPS 等仍会移除。
- 4 个 NVJPEG 会话按显存大小创建；会话全忙或图片小于 512×512 时该任务走 CPU。灰度、CMYK/YCCK 回退 CPU（CMYK 最终会被跳过）。
- 有 ICC 的 JPG 和非 1 方向图片仍可走 GPU 编码；小于 512×512 的图走 CPU；NVJPEG 失败时回退 CPU。

### Intel oneVPL / Quick Sync

- 生产模式只接受硬件实现（`MFX_IMPL_TYPE_HARDWARE`）。需要 Intel 核显/Arc 显卡及随 Intel 显卡驱动安装的 oneVPL GPU Runtime。
- 本工具内嵌 oneVPL dispatcher（`libvpl.dll`）和所需 VC 运行库，不内嵌 Intel 的 `libmfx64-gen.dll`；dispatcher 从 Windows 驱动库中发现已安装的 Intel 实现。
- 当前只把 **JPEG 编码**放到 oneVPL：CPU TurboJPEG 解码并摆正、保留 ICC，oneVPL 输出 YUV420 编码结果。JPEG 解码仍由 CPU 完成。
- 质量 90 及以上不走 oneVPL，保留 CPU 的 4:4:4 行为；灰度、CMYK/YCCK 也回退 CPU。
- 这台测试机是 i9-14900KF，无 Intel 核显，因此未能在 Quick Sync 硬件上测量性能。oneVPL 编码逻辑、方向处理、ICC 保留用 Intel 官方 oneVPL CPU 参考实现（`libvplswref64.dll`）跑通；在无 Intel 核显的普通运行中探针会正确报告不可用并回退 CPU。

### PNG

- PNG 解码/重编码仍在 CPU 上完成，使用 SIMD 滤波与 klauspost zlib。GPU 不参与 PNG。

## 功能

- **批量压缩**：一次队列最多 2000 张；支持选择文件、递归选择文件夹、拖入文件。文件夹来源会保留相对层级。
- **高性能**：
  - JPG CPU 路径：内嵌 libjpeg-turbo 3.2.2（TurboJPEG 3.2）SIMD 编解码，开启优化 Huffman 表。
  - JPG GPU 路径：NVIDIA NVJPEG / Intel oneVPL Quick Sync（能力见上）。
  - PNG：无损重编码，SSE2 / SSSE3 SIMD 滤波 + klauspost zlib 后端。
  - 多核并行：根据逻辑 CPU 数量最多 32 路并行，并按内存预算调度任务。
- **安全写入**：
  - 原文件永远不修改。
   - 输出先写入同目录临时文件，再原子移动到新名字；不会留下半截目标文件。
   - 从不覆盖已有文件（包括之前的压缩结果）；重名自动变为 `文件名_2.jpg`。两个 PicSqueeze 同时写同一目录时，冲突的一方会换下一个可用名，不会覆盖另一方刚写出的文件。
  - 若重编码结果没有比原图小，输出保存原图原始字节（标注「保留原图」）。
- **方向与色彩**：
  - JPG 按 EXIF Orientation 摆正像素后再编码；重新编码的 JPG 不再包含 EXIF。
  - 重新编码的 JPG 保留 ICC 色彩配置；PNG 保留 `iCCP`、`sRGB`、`gAMA`、`cHRM` 块。
  - 移除 EXIF、GPS、XMP、注释、时间等元数据；若采用「保留原图」回退，原图元数据也会随原始字节保留。
- **预览**：并排对比的是实际压缩输出文件，不是估算图；支持缩放和滚动查看细节。
- **取消与继续**：取消后，排队任务变为已取消；正在编码的任务会完成并保存。再次点开始只处理未完成任务。
- **重新压缩**：全部完成后按钮变为「重新压缩」。每次重新压缩都会生成新文件，不覆盖旧文件。
- **后台缩略图让路**：压缩进行中，尚未开始的缩略图解码会让路，优先保证压缩吞吐。
- **隐私**：应用内无联网代码；本机界面服务只监听 `127.0.0.1` 随机端口并用每次启动的随机令牌保护。

## 处理范围与限制

- 支持：`.jpg`、`.jpeg`、`.jpe`、`.png`（按文件魔数判断实际格式，扩展名与实际格式不符会拒收）。
- 不支持并会跳过：APNG 动图、CMYK / YCCK 印刷用 JPEG、HEIC / WebP / GIF / BMP 等其他格式。截断或损坏到无法完整解码的 JPEG 会在 GPU 和 CPU 路径一致报错，不生成输出；不会把硬件能容错解出的残缺图当成成功结果。
- 单张图片最多 2 亿像素；实际还受内存预算限制（约物理内存的一半）。超出时该行会标记原因，不生成输出文件。
- 拖入路径的单文件上限 1 GB；会先复制到 `%LOCALAPPDATA%\PicSqueeze\inbox` 再处理，正常退出时删除本次临时副本。
- 这是有损 JPG 重编码（质量由滑块决定）与无损 PNG 重编码。没有「JPG 无损优化」模式。
- 不同 JPEG 后端的质量/体积不逐字节相同：同一质量下 NVJPEG、oneVPL、TurboJPEG 的输出字节可能不同。回退 CPU 时会自动改用对应 CPU 输出。
- PNG「最小体积」使用 zlib 9，输出更小但明显更慢。
- 关闭窗口会中断当前批次；已完成输出保留，输出目录里可能残留 `.picsqueeze-*.tmp` 临时文件，可安全删除。
- EXE 未做代码签名，SmartScreen 可能提示「Windows 已保护你的电脑」；选择「更多信息 → 仍要运行」。

## 数据与设置

- 设置文件：`%LOCALAPPDATA%\PicSqueeze\settings.json`
- WebView2 用户数据：`%LOCALAPPDATA%\PicSqueeze\WebView2`
- 编解码运行库：首次启动时释放到 `%LOCALAPPDATA%\PicSqueeze\runtime\`（含 NVJPEG / CUDA Runtime、oneVPL dispatcher 与其 VC 运行库、TurboJPEG）
- 临时拖入文件在正常退出时删除；进程被强制结束留下的旧会话目录会在 7 天后清理。

## 性能实测（摘要）

完整方法、原始结果和限制见 [BENCHMARK.md](BENCHMARK.md)。

测试机：Windows 11 专业版（10.0.26200），Intel Core i9-14900KF（24 核 / 32 线程，无 Intel 核显），NVIDIA GeForce RTX 4090，127.8 GB 内存。对比对象：Python 3.11.9 + Pillow 13.0.0 **单进程**顺序处理。每个配置 3 个新启动的 EXE 进程，每次只压 1 批 48 张；Pillow 同样 3 个新进程。

| 批次（48 张） | PicSqueeze 1.1.0 中位耗时 | Pillow 中位耗时 | 中位加速比 | 体积结果 |
|---|---:|---:|---:|---|
| PNG，347.17 MB，默认均衡（纯 CPU） | 0.858 s | 102.3527 s | **119.29×** | 226.61 MB（−34.73%）；Pillow 209.27 MB（−39.72%） |
| JPG，104.67 MB，质量 82，NVJPEG 开启 | 0.261 s | 3.9788 s | **15.24×** | 49.89 MB（−52.33%）；Pillow 49.90 MB（−52.32%） |
| JPG，同上，强制 CPU（对照） | 0.271 s | 3.9788 s | 14.68× | 49.90 MB（−52.32%） |

- JPG 的 NVJPEG 路径在本机 32 线程大批次里只比 CPU 快约 **3.8%**；低并发、单张大图时 GPU 收益更明显（CPU 并发已经很高的机器上，瓶颈变成内存带宽）。
- **100× 以上仍然只在默认设置下的大批量 PNG 上成立**；JPG 实测约 15×，没有达到 100×。这是这台机器、这批语料、这个 Pillow 单进程基线的实测结果，不是任意电脑/图片的保证。
- PNG 默认模式比 Pillow 的最慢优化档输出大 8.3%，换更快速度。

## 开发与验证

```powershell
# 在 PicSqueeze 源码目录
go test ./... -count=1
go vet ./...
.\build.ps1

# 重新编译 oneVPL C 辅助模块（需要 `pip install ziglang`）
.\native\build.ps1
```

- 已验证：
  - 编解码单元测试、Go 后端测试。
  - NVJPEG：1280×960 编解码、EXIF 方向 6 旋转、ICC APP2 保留、截断 JPEG 拒收；真实 EXE 在 RTX 4090 上通过 48 张 JPG 基准与 WebView2 端到端测试。
  - oneVPL：用 Intel 官方 CPU 参考实现（测试环境变量 `PICSQUEEZE_VPL_ALLOW_SOFTWARE=1` + `ONEVPL_SEARCH_PATH` 指向参考实现目录）验证 JPEG 编码、方向处理和 ICC 保留；无 Intel 核显时硬件探针失败并自动回退 CPU。
  - 真实 EXE 的 WebView2 端到端测试：上传、拖入文件、压缩、预览、保留原图、单图自动预览、取消/继续、设置重启持久化与正常退出清理；原生文件/文件夹对话框开关。
  - 真实 EXE 黑盒回归：36 项格式/无效输入矩阵、96 张取消再继续、两实例并发同名输出不覆盖；测试与原始报告位于工作区 `test/`，不随发布包分发。
- 未验证：Intel Quick Sync 硬件上的真实速度与输出（本机无 Intel 核显）。oneVPL 生产路径只接受硬件实现。
- 基准脚本、语料与原始 JSON 位于工作区 `benchmarks/`，不随发布包分发。

## 许可

应用源码采用 MIT 许可，见 `LICENSE`。第三方组件许可见 `licenses/` 和 `THIRD_PARTY_NOTICES.txt`。
