# OpenTelemetry 接入

[English](README.md) · [FastKit](../../README.zh.md)

独立的 Go 1.26+ 可选子模块，通过官方 OpenTelemetry SDK 与导出器提供
OTLP/HTTP 指标和链路追踪，运行时由宿主管理。只引入
`github.com/fastabc/fastkit/observe` 时，根 SDK 保持零外部依赖。
仅需 Prometheus 或 Collector 的 Prometheus 接收器抓取时，优先使用根包的
Registry 与显式挂载的 `observe/prom.Handler`。

使用 `go get github.com/fastabc/fastkit/observe/otel@v0.5.0` 安装独立版本的适配器；它不改变根 SDK 的依赖图。开发时使用 `make test-submodules` 或 `make lint MODULES=observe/otel`；参见[发版门禁](../../docs/releasing.zh.md)。

## 显式运行时与生命周期

```go
// Imports: context, time, github.com/fastabc/fastkit/observe,
// and github.com/fastabc/fastkit/observe/otel.
func newTelemetry(ctx context.Context, r *observe.Registry) (*otel.Runtime, error) {
	return otel.New(ctx, otel.Config{
		ServiceName: "example",
		Endpoint:    "https://collector.example:4318",
		Metrics:     true,
		Source:      r,
		Traces:      true,
		Interval:    30 * time.Second,
		Timeout:     5 * time.Second,
	})
}
```

```go
// Import time and context.
func stopTelemetry(rt *otel.Runtime) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return rt.Shutdown(ctx)
}
```

指定由运维方控制的 HTTPS 地址，使用 OTLP 基础 URL 而非特定信号路径，
运行时会追加标准路径。HTTP 为显式明文；推荐 HTTPS 或可信的本地 Collector。Collector 地址、请求头与资源属性不能直接来自不可信
请求，日志不应记录导出凭据。自定义 HTTP 客户端可应用宿主自己的信任根及
传输策略；自定义客户端及其传输资源仍由宿主管理。默认不跟随重定向。SDK
会合并 `OTEL_RESOURCE_ATTRIBUTES`，显式资源属性优先；环境变量也不能加载秘密
属性。信号按需启用，监听器由宿主管理，不安装全局 Provider。

Prometheus 和 OTLP 指标可以复用同一 Registry。可选 `Source` 在每次采集时
从快照导出相同的 Counter/Gauge/Histogram。计数器及经典直方图桶保持累计语义，
并使用实际注册时间；自定义 Source 未提供 `Sample.StartTime` 时不填造时间。
标签使用数量有限的值，不使用任务/请求 ID、用户输入或秘密信息。OTLP 快照只允许明确非负的测量域：使用
`Registry.NonNegativeHistogram`，或在可信外部累计源声明
`HistogramSnapshot.NonNegative`。普通有符号或未知测量域被拒绝，而不是设置误导性的 sum；
Prometheus 可以继续呈现有符号观测。Source 指标保留原名，
归于 `github.com/fastabc/fastkit/observe` Scope；原生指标可显式指定单位与
独立 Scope。

仅提供非 nil 的 `Source` 即可启用快照导出。其 Snapshot 是同步调用，须及时返回稳定、独立快照并支持并发访问
（SDK 无法强制取消任意自定义回调）。需要 OTel 原生指标另行启用 `Metrics: true`，链路追踪启用
`Traces: true`；未启用的 Provider 返回独立空操作实现。

通过 `rt.MeterProvider()`、`rt.TracerProvider()` 使用 OTel 原生采集能力，
也可直接将 `rt` 作为 `otel.Provider` 注入宿主领域适配器；测试或外部 SDK 可用
`otel.Providers` 适配，并通过 `otel.MeterProviderOf`、`otel.TracerProviderOf`、
`otel.PropagatorOf` 安全解析，不读取全局 OTel 状态。多个 `observe.Source`
可用 `observe.MultiSource` 组合后统一抓取或导出。通过 `rt.Propagator()` 显式传递 W3C Trace Context Level 1
（`PropagatorOf` 默认路径使用同一契约，宿主显式注入的 propagator 保持原样），并可通过 `otel.SpanContextFromTraceContext`、`otel.TraceContextFromSpanContext`
与 `otel.ContextWithTraceContext` 桥接 `observe/trace.Context` 与 OTel SDK。
有效 ID 和 local/remote 属性保留，出站只带 W3C Level 1 sampled 位；无效或超预算的可选
tracestate 被丢弃，不丢 ID。`trace.Context.StateDropped()` 是本地诊断标志，不序列化到
SDK SpanContext 或线上协议。SDK 创建子 span 后用 `otel.CurrentTraceContext(childCtx)`
读取当前身份；入口的 FastKit 父 context 不会自动变化。纯叶包的 `trace.New()`
默认不采样，宿主可显式 `WithSampled(true)`。不要将凭据、原始载荷或无界属性写入追踪，也不要通过 Source 和原生
Meter 重复记录相同的指标。

以返回的 TracerProvider 记录 span。需要时主动调用 `rt.ForceFlush(ctx)`；
关闭时先停止生产遥测数据、结束 span，再使用独立的有界 context 调用
`rt.Shutdown(ctx)`。等待者超时只结束本次等待，可再次调用以获取真实退场结果。两个信号分别执行最后排空，
预算为 HTTP 超时的两倍，最多两分钟；不配合取消的宿主 Source/Transport 仍可能延迟退出。
生命周期内已观察到的 HTTP 导出失败会在 flush/shutdown 报告，不代表远端持久化。
SDK 自身开启内部观测环境开关时可能读取全局 Provider，FastKit 不设置全局状态。默认追踪采样遵循父 span，
所有根 span 参与采样；生产宿主应按负载显式选择采样策略。SDK 使用有界
追踪批处理队列（2048 span，单批最多 512，默认 5s 周期），原生指标基数限制
为每 instrument 2000。单个指标请求最多 1024 个 datapoints，不是字节上限。
根 Registry 同时控制序列、直方图展开点数、估算字节和标签；宿主用 `observe.Measure`、
`Cost.Fits` 预留容量，自定义 Source 自行约束原始快照。不同进程默认使用
SDK 环境配置的 `service.instance.id` 或进程级随机 UUID；同一进程内的独立生产者
若共用 service.name，应显式提供不同实例 ID。

## 职责边界

本模块只提供通用指标和链路基础设施。宿主继续负责领域事件、策略/审计记录、
日志 Sink、就绪状态语义、流/拓扑模型与安全决策。领域适配器可复用 Provider，
但不迁入 FastKit。暂不提供 OTLP/gRPC 导出、日志导出、Collector 部署及
自动 HTTP/框架插桩。
