# PicSqueeze 1.1.0 性能实测

测试日期：2026-12-21（Asia/Shanghai）  
测试对象：`PicSqueeze.exe` 1.1.0（最终发布构建，x64）  
基线工具：Python 3.11.9 + Pillow 13.0.0，**单进程顺序执行**

## 1. 结果

每个配置都使用 **3 个新启动的 PicSqueeze.exe 进程**，每个进程上传并压缩 1 批 48 张图片；Pillow 也用 3 个新进程各跑 1 次。下表取 3 次中位数。

| 项目 | PNG 批次 | JPG 批次（NVJPEG 开启） | JPG 批次（强制 CPU 对照） |
|---|---:|---:|---:|
| 文件数 | 48（16 张不同图片 × 3 份拷贝） | 48（16 张不同图片 × 3 份拷贝） | 同左 |
| 输入总量 | 347.17 MB | 104.67 MB | 104.67 MB |
| 设置 | JPG 质量 82，PNG 均衡（zlib 6） | 质量 82 | 质量 82 |
| PicSqueeze 3 次耗时 | 0.865 / 0.858 / 0.858 s | 0.260 / 0.261 / 0.268 s | 0.263 / 0.271 / 0.274 s |
| **PicSqueeze 中位耗时** | **0.858 s** | **0.261 s** | **0.271 s** |
| PicSqueeze 原图吞吐（3 次） | 401.0 / 404.5 / 404.4 MB/s | 402.3 / 400.1 / 389.2 MB/s | 397.7 / 385.5 / 381.0 MB/s |
| Pillow 3 次耗时 | 102.2998 / 102.3527 / 102.5583 s | 3.9549 / 4.0569 / 3.9788 s | 同左 |
| **Pillow 中位耗时** | **102.3527 s** | **3.9788 s** | **3.9788 s** |
| **中位加速比** | **119.29×** | **15.24×** | **14.68×** |
| PicSqueeze 输出 | 226.61 MB（节省 34.73%） | 49.89 MB（节省 52.33%） | 49.90 MB（节省 52.32%） |
| Pillow 输出 | 209.27 MB（节省 39.72%） | 49.90 MB（节省 52.32%） | 同左 |

JPG 的 GPU 与 CPU 对照使用同一台机器、同一批输入：

- NVJPEG 开启：0.261 s（中位数）
- 强制 CPU（通过 `CUDA_VISIBLE_DEVICES=-1` 让 CUDA 探针失败，应用自动回退）：0.271 s
- 在这个 32 线程、批量 48 张的场景里，NVJPEG 只快约 3.8%（`0.271 / 0.261 = 1.038`）。
- 原因是 CPU 路径本身已经用满 32 线程；而 NVJPEG 池只有 4 个会话，其余工作线程仍走 CPU。GPU 更适合低并行度、单张大图场景。

额外低并发观察（编解码层 `benchmarks/speed`，16 张 JPG，单 worker）：NVJPEG 0.459 s 对 CPU 约 1.05 s，约 2.3×。此项是另一个基准工具、另一个进程设置，不与上表混算。

Pillow 命令行设置与 `benchmarks/pillow_baseline.py` 一致：

- JPG：`quality=82, optimize=True, subsampling=2`（4:2:0），按 EXIF 方向摆正后重编码。
- PNG：`optimize=True, compress_level=9`。

PicSqueeze 设置：

- JPG：质量 82，CPU 路径为 4:2:0 + Huffman 优化；NVJPEG 路径由驱动编码，输出大小会随落到 GPU 会话上的图片数有约 0.01 MB 的浮动。
- PNG：默认「均衡」模式，zlib 6，无损。比 Pillow 的「zlib 9 + optimize」输出大 8.3%，换明显更高速度。
- PNG 全程 CPU；GPU 集成不参与 PNG 编解码。

## 2. 结论与边界

- **默认设置下的大批量 PNG 达到并超过 100×**：本机 48 张、347 MB 的批次最终 EXE 实测 119.29×。
- **JPG 没有达到 100×**：48 张批次约 15.2×（GPU）或 14.7×（CPU）。相比 Pillow 单进程的收益主要来自多线程并行，而不是 GPU 单方面带来数量级提升。
- **Intel Quick Sync 没有性能数据**：本机 CPU 是 i9-14900KF，没有 Intel 核显。oneVPL 编码路径用 Intel 官方 oneVPL CPU 参考实现验证了 API 正确性（编码、方向、ICC）；未在 Intel 核显硬件上实测速度。生产代码只接受硬件实现，探针失败时回退 CPU。
- 100× 是**本次测试条件**的实测值，不是任意电脑、任意图片、任意设置下的承诺。影响倍率的因素包括：CPU 核数、内存带宽、批次大小、图片尺寸、PNG 档位、输入是否已经压缩过、输出磁盘以及基线工具及其线程数。
- 测试环境没有锁定 CPU 频率或清空系统后台进程。

## 3. 环境和语料

- 系统：Microsoft Windows 11 专业版，版本 10.0.26200，64 位
- CPU：Intel Core i9-14900KF，24 核 / 32 逻辑线程，**无 Intel 核显**
- GPU：NVIDIA GeForce RTX 4090 24 GB（驱动 32.0.16.2147，CUDA UMD 13.5）
- 内存：127.8 GB
- WebView2 Runtime 159.0.4402.72
- Python / Pillow：3.11.9 / 13.0.0
- Go：1.26.4

批次语料：

- **PNG 批次**：`benchmarks/corpus-big-png`，347,171,358 字节，由 16 张不同图片复制成 3 份组成。
  - 8 张照片型 PNG：8 张 Picsum 样例照片转换成无损 PNG（`benchmarks/corpus/png-photo/`）。
  - 8 张截图型 PNG：`benchmarks/make_corpus.py` 生成的 2560×1440 界面图（`benchmarks/corpus/png-screen/`）。
- **JPG 批次**：`benchmarks/corpus-big-jpg`，104,672,745 字节，由 16 张高画质 JPG 复制成 3 份组成。
  - 16 张高画质输入由 Picsum 样例照片以 `quality=95, subsampling=0, optimize=False` 重存（`benchmarks/make_hq_jpg.py`），用来模拟相机或原始导出文件。Picsum 的原始下载文件本身已被网站压缩，直接作为输入时经常无法再压小，因此未用于 JPG 基准。
  - 这些照片仅用于本地测试，不随发布包分发。

## 4. 方法

1. 每个测量点启动一个新 `PicSqueeze.exe` 进程（最终发布构建）。
2. 用与拖入文件相同的本机上传接口把 48 个文件放入队列（上传和复制到 inbox 的时间不计入压缩耗时）。
3. 在真实 WebView2 界面点「开始压缩」，读取引擎计时器：从任务开始到所有 worker 结束并写盘完成，包含读原图、解码、编码、写临时文件、重命名等全部环节。每个进程只压这一批。
4. Pillow 在独立新进程中用 `benchmarks/pillow_baseline.py` 对同一批 48 个文件顺序执行；计时覆盖读文件、打开、解码、重编码、写文件和「未变小则保留原图」判断，不含 Python / Pillow 的导入启动时间。
5. 中位数相除得到加速比，保留两位小数。

**为什么每个配置用 3 个新进程，而不是同一进程连续点 3 次「重新压缩」？** 在同一进程连续压 3 批时观察到第 2、3 批明显变慢（所有任务的 CPU 时间约翻倍，判为持续全核负载后的降频或后台干扰，而非代码路径变化）。因此最终报告采用 3 个新进程、每个只压 1 批的方式，避免把系统热状态/后台干扰当成产品性能。所有引用的耗时都是新进程中的第 1 批。

- 原始结果：
  - `benchmarks/final-app-png-big.json`、`benchmarks/final-app-jpg-big.json`、`benchmarks/final-app-jpg-cpu-big.json`（合并后的 3 次结果）
  - `benchmarks/final-app-*-fresh*.json`（每次新进程的原始输出）
  - `benchmarks/final-summary.json`（机器可读汇总）
  - `benchmarks/runs/pillow-*.json`（每组 3 次基线原始 JSON）

## 5. 复现线索

测试脚本和语料保存在工作区 `benchmarks/` 目录（不随发布包分发）：

```powershell
# 基线
python benchmarks\pillow_baseline.py benchmarks\corpus-big-png <输出目录> png
python benchmarks\pillow_baseline.py benchmarks\corpus-big-jpg <输出目录> jpg

# 在真实 PicSqueeze.exe 上测新进程单批
$env:PICSQUEEZE_EXE = "..\release\PicSqueeze.exe"
$env:PS_BENCH_RUNS = "1"
$env:PS_BENCH_CORPUS = "benchmarks/corpus-big-jpg"
$env:PS_BENCH_FORMAT = "jpg"
$env:PS_BENCH_BASELINE = "pillow-jpg-big.json"
$env:PS_BENCH_REPORT = "final-app-jpg-big-fresh1.json"
$env:PS_BENCH_SCREENSHOT = "15-real-benchmark-48jpg.png"
node benchmarks\uitest\e2e_benchmark.js

# 强制 CPU 对照（CUDA 探针失败即自动回退 CPU）
$env:CUDA_VISIBLE_DEVICES = "-1"
node benchmarks\uitest\e2e_benchmark.js
```

`e2e_benchmark.js` 会临时把输出位置指向 `benchmarks/bench-app-out`，测试结束后恢复原来的设置并删除测试输出。它需要工作区里的 `benchmarks/uitest/node_modules`（`playwright-core`）和已安装的 Microsoft Edge。
