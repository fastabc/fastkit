# OpenTelemetry 接入

[English](README.md) · [FastKit](../../README.zh.md)

独立的 Go 1.26+ 可选子模块，通过官方 OpenTelemetry SDK 与导出器提供
OTLP/HTTP 指标和链路追踪，运行时由宿主管理。只引入
`github.com/fastabc/fastkit/observe` 时，根 SDK 保持零外部依赖。
仅需 Prometheus 或 Collector 的 Prometheus 接收器抓取时，优先使用根包的
Registry 与私有抓取 Handler。

该子模块**尚未发布**。在 FastKit 源码树中使用 `make test-submodules` 或
`make lint MODULES=observe/otel` 验证。待定根依赖 v0.3.8 正式发布并完成独立
验收后，才可发布此适配器；参见[发版门禁](../../docs/releasing.zh.md)。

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
标签使用数量有限的值，不使用任务/请求 ID、用户输入或秘密信息。允许负值
的直方图，其总和并不保证单调，不能当作计数器。Source 指标保留原名，
归于 `github.com/fastabc/fastkit/observe` Scope；原生指标可显式指定单位与
独立 Scope。

仅提供非 nil 的 `Source` 即可启用快照导出。其 Snapshot 是同步调用，须及时返回稳定、独立快照并支持并发访问
（SDK 无法强制取消任意自定义回调）。需要 OTel 原生指标另行启用 `Metrics: true`，链路追踪启用
`Traces: true`；未启用的 Provider 返回独立空操作实现。

通过 `rt.MeterProvider()`、`rt.TracerProvider()` 使用 OTel 原生采集能力，
也可直接将 `rt` 作为 `otel.Provider` 注入宿主领域适配器；测试或外部 SDK 可用
`otel.Providers` 适配，并通过 `otel.MeterProviderOf`、`otel.TracerProviderOf`、
`otel.PropagatorOf` 安全解析，不读取全局 OTel 状态。多个 `observe.Source`
可用 `observe.MultiSource` 组合后统一抓取或导出。通过 `rt.Propagator()` 显式传递 W3C Trace
Context，并可通过 `otel.SpanContextFromTraceContext`、`otel.TraceContextFromSpanContext`
与 `otel.ContextWithTraceContext` 在零依赖 `observe.TraceContext` 与 OpenTelemetry
`trace.SpanContext` 间无损桥接（不触碰任何全局状态）。不要将凭据、原始载荷或无界属性写入追踪，也不要通过 Source 和原生
Meter 重复记录相同的指标。

以返回的 TracerProvider 记录 span。需要时主动调用 `rt.ForceFlush(ctx)`；
关闭时先停止生产遥测数据、结束 span，再使用独立的有界 context 调用
`rt.Shutdown(ctx)`。启动时的 context 不代替关闭管理。默认追踪采样遵循父 span，
所有根 span 参与采样；生产宿主应按负载显式选择采样策略。SDK 使用有界
追踪批处理队列（2048 span，单批最多 512，默认 5s 周期），原生指标基数限制
为每 instrument 2000。根 Registry 自有 `MaxSeries` 和 `MaxBuckets` 限制，
不代表所有外部属性字符串都具有大小限制。

## 职责边界

本模块只提供通用指标和链路基础设施。宿主继续负责领域事件、策略/审计记录、
日志 Sink、就绪状态语义、流/拓扑模型与安全决策。领域适配器可复用 Provider，
但不迁入 FastKit。暂不提供 OTLP/gRPC 导出、日志导出、Collector 部署及
自动 HTTP/框架插桩。
