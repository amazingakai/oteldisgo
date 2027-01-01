package oteldisgo

import (
	"fmt"
	"runtime/debug"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	otelmetric "go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	oteltrace "go.opentelemetry.io/otel/trace"
)

const Module = "github.com/disgoorg/oteldisgo"

var Version = getVersion()

func getVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if ok {
		for _, dep := range bi.Deps {
			if dep.Path == Module {
				if dep.Replace != nil {
					dep = dep.Replace
				}
				if dep.Version != "" && dep.Version != "(devel)" {
					return dep.Version
				}
				return ""
			}
		}
	}
	return ""
}

type panicError struct {
	value any
}

func (e panicError) Error() string {
	return fmt.Sprintf("panic: %v", e.value)
}

func (panicError) ErrorType() string {
	return "panic"
}

func Middleware(opts ...ConfigOpt) handler.Middleware {
	cfg := defaultConfig()
	cfg.apply(opts)

	var tracerOpts []oteltrace.TracerOption
	var meterOpts []otelmetric.MeterOption
	if Version != "" {
		tracerOpts = append(tracerOpts, oteltrace.WithInstrumentationVersion(Version))
		meterOpts = append(meterOpts, otelmetric.WithInstrumentationVersion(Version))
	}

	tracer := cfg.TracerProvider.Tracer(Module, tracerOpts...)
	meter := cfg.MeterProvider.Meter(Module, meterOpts...)

	durationHistogram, err := meter.Float64Histogram(
		MetricDiscordInteractionDuration,
		otelmetric.WithDescription("Duration of Discord interaction handling."),
		otelmetric.WithUnit("s"),
		otelmetric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10),
	)
	if err != nil {
		otel.Handle(err)
	}

	activeInteractions, err := meter.Int64UpDownCounter(
		MetricDiscordInteractionActive,
		otelmetric.WithDescription("Number of currently active Discord interactions being handled."),
		otelmetric.WithUnit("{interaction}"),
	)
	if err != nil {
		otel.Handle(err)
	}

	startOpts := make([]oteltrace.SpanStartOption, 0, len(cfg.SpanStartOptions)+2)
	startOpts = append(startOpts, oteltrace.WithSpanKind(oteltrace.SpanKindServer))
	if len(cfg.Attributes) > 0 {
		startOpts = append(startOpts, oteltrace.WithAttributes(cfg.Attributes...))
	}
	startOpts = append(startOpts, cfg.SpanStartOptions...)

	return func(handler handler.Handler) handler.Handler {
		h := &otelHandler{
			handler:            handler,
			tracer:             tracer,
			meter:              meter,
			filter:             cfg.Filter,
			spanNameFormatter:  cfg.SpanNameFormatter,
			spanStartOptions:   startOpts,
			includeUserIDs:     cfg.IncludeUserIDs,
			durationHistogram:  durationHistogram,
			activeInteractions: activeInteractions,
		}
		return h.Handle
	}
}

type otelHandler struct {
	handler            handler.Handler
	tracer             oteltrace.Tracer
	meter              otelmetric.Meter
	filter             FilterFunc
	spanNameFormatter  SpanNameFormatter
	spanStartOptions   []oteltrace.SpanStartOption
	includeUserIDs     bool
	durationHistogram  otelmetric.Float64Histogram
	activeInteractions otelmetric.Int64UpDownCounter
}

func activeAttrSet(t discord.InteractionType) otelmetric.MeasurementOption {
	return otelmetric.WithAttributeSet(attribute.NewSet(interactionTypeAttr(t)))
}

var (
	activeInteractionUnknown = otelmetric.WithAttributeSet(attribute.NewSet(DiscordInteractionTypeUnknown))
	activeInteractionAttrs   = map[discord.InteractionType]otelmetric.MeasurementOption{
		discord.InteractionTypePing:               activeAttrSet(discord.InteractionTypePing),
		discord.InteractionTypeApplicationCommand: activeAttrSet(discord.InteractionTypeApplicationCommand),
		discord.InteractionTypeComponent:          activeAttrSet(discord.InteractionTypeComponent),
		discord.InteractionTypeAutocomplete:       activeAttrSet(discord.InteractionTypeAutocomplete),
		discord.InteractionTypeModalSubmit:        activeAttrSet(discord.InteractionTypeModalSubmit),
	}
)

func (h *otelHandler) Handle(e *handler.InteractionEvent) (err error) {
	if h.filter != nil && !h.filter(e) {
		return h.handler(e)
	}

	interactionType := e.Type()
	spanName := h.spanNameFormatter(e)

	ctx, span := h.tracer.Start(e.Ctx, spanName, h.spanStartOptions...)
	e.Ctx = ctx

	if span.IsRecording() {
		span.SetAttributes(interactionAttributes(e, h.includeUserIDs)...)
	}

	activeAttrs, ok := activeInteractionAttrs[interactionType]
	if !ok {
		activeAttrs = activeInteractionUnknown
	}
	h.activeInteractions.Add(ctx, 1, activeAttrs)

	start := time.Now()
	defer func() {
		duration := time.Since(start).Seconds()

		panicked := recover()
		didPanic := panicked != nil

		// Route pattern (e.Pattern) is populated by disgo's router during h.handler(e),
		// so refresh the span name afterwards when it changes.
		if e.Pattern != "" {
			if updated := h.spanNameFormatter(e); updated != spanName {
				spanName = updated
				span.SetName(spanName)
			}
		}

		var recordedErr error
		if didPanic {
			if rErr, ok := panicked.(error); ok {
				recordedErr = rErr
			} else {
				recordedErr = panicError{value: panicked}
			}
		} else {
			recordedErr = err
		}

		var metricAttrBuf [3]attribute.KeyValue
		metricAttrBuf[0] = interactionTypeAttr(interactionType)
		metricAttrBuf[1] = DiscordInteractionName(spanName)
		n := 2

		if recordedErr != nil {
			span.RecordError(recordedErr)
			span.SetStatus(codes.Error, recordedErr.Error())
			errorTypeAttr := semconv.ErrorType(recordedErr)
			span.SetAttributes(errorTypeAttr)
			metricAttrBuf[n] = errorTypeAttr
			n++
		}

		metricAttrs := otelmetric.WithAttributeSet(attribute.NewSet(metricAttrBuf[:n]...))

		h.durationHistogram.Record(ctx, duration, metricAttrs)
		h.activeInteractions.Add(ctx, -1, activeAttrs)
		span.End()

		if didPanic {
			panic(panicked)
		}
	}()

	err = h.handler(e)
	return err
}

func interactionAttributes(e *handler.InteractionEvent, includeUserIDs bool) []attribute.KeyValue {
	attr := make([]attribute.KeyValue, 0, 13)

	switch i := e.Interaction.(type) {
	case discord.ApplicationCommandInteraction:
		switch d := i.Data.(type) {
		case discord.SlashCommandInteractionData:
			if d.SubCommandName != nil {
				attr = append(attr, DiscordInteractionCommandSubcommand(*d.SubCommandName))
			}
			if d.SubCommandGroupName != nil {
				attr = append(attr, DiscordInteractionCommandSubcommandGroup(*d.SubCommandGroupName))
			}
			attr = append(attr, DiscordInteractionCommandPath(d.CommandPath()))
		case discord.UserCommandInteractionData:
			if includeUserIDs {
				attr = append(attr, DiscordInteractionCommandUserID(d.TargetID().String()))
			}
		case discord.MessageCommandInteractionData:
			attr = append(attr, DiscordInteractionCommandMessageID(d.TargetID().String()))
		}
		attr = append(attr,
			DiscordInteractionCommandName(i.Data.CommandName()),
			DiscordInteractionCommandID(i.Data.CommandID().String()),
		)
		if i.Data.GuildID() != nil {
			attr = append(attr, DiscordInteractionCommandGuildID(i.Data.GuildID().String()))
		}
	case discord.AutocompleteInteraction:
		if i.Data.SubCommandName != nil {
			attr = append(attr, DiscordInteractionCommandSubcommand(*i.Data.SubCommandName))
		}
		if i.Data.SubCommandGroupName != nil {
			attr = append(attr, DiscordInteractionCommandSubcommandGroup(*i.Data.SubCommandGroupName))
		}
		attr = append(attr,
			DiscordInteractionCommandPath(i.Data.CommandPath()),
			DiscordInteractionCommandName(i.Data.CommandName),
			DiscordInteractionCommandID(i.Data.CommandID.String()),
		)
		if i.Data.GuildID != nil {
			attr = append(attr, DiscordInteractionCommandGuildID(i.Data.GuildID.String()))
		}
	case discord.ComponentInteraction:
		attr = append(attr,
			componentTypeAttr(i.Data.Type()),
			DiscordInteractionComponentCustomID(i.Data.CustomID()),
		)
	case discord.ModalSubmitInteraction:
		attr = append(attr,
			DiscordInteractionModalCustomID(i.Data.CustomID),
		)
	}

	attr = append(attr,
		interactionTypeAttr(e.Type()),
		DiscordInteractionID(e.ID().String()),
		DiscordInteractionApplicationID(e.ApplicationID().String()),
		DiscordInteractionCreatedAt(e.CreatedAt().UTC().Format(time.RFC3339Nano)),
	)
	if includeUserIDs && e.User().ID != 0 {
		attr = append(attr, DiscordInteractionUserID(e.User().ID.String()))
	}
	if e.Channel().MessageChannel != nil {
		attr = append(attr, DiscordInteractionChannelID(e.Channel().ID().String()))
	}
	if e.GuildID() != nil {
		attr = append(attr, DiscordInteractionGuildID(e.GuildID().String()))
	}
	return attr
}

func defaultSpanNameFormatter(e *handler.InteractionEvent) string {
	var spanPrefix string
	switch i := e.Interaction.(type) {
	case discord.ApplicationCommandInteraction:
		switch i.Data.(type) {
		case discord.SlashCommandInteractionData:
			spanPrefix = "SlashCommand"
		case discord.UserCommandInteractionData:
			spanPrefix = "UserCommand"
		case discord.MessageCommandInteractionData:
			spanPrefix = "MessageCommand"
		case discord.EntryPointCommandInteractionData:
			spanPrefix = "EntryPointCommand"
		default:
			spanPrefix = "ApplicationCommand"
		}
		if e.Pattern != "" {
			return spanPrefix + ": " + e.Pattern
		}
		if d, ok := i.Data.(discord.SlashCommandInteractionData); ok {
			return spanPrefix + ": " + d.CommandPath()
		}
		return spanPrefix + ": /" + i.Data.CommandName()
	case discord.AutocompleteInteraction:
		if e.Pattern != "" {
			return "Autocomplete: " + e.Pattern
		}
		return "Autocomplete: " + i.Data.CommandPath()
	case discord.ComponentInteraction:
		switch i.Data.(type) {
		case discord.ButtonInteractionData:
			if e.Pattern != "" {
				return "Button: " + e.Pattern
			}
			return "Button: unmatched"
		case discord.SelectMenuInteractionData:
			if e.Pattern != "" {
				return "SelectMenu: " + e.Pattern
			}
			return "SelectMenu: unmatched"
		case discord.MenuActionItemInteractionData:
			if e.Pattern != "" {
				return "MenuActionItem: " + e.Pattern
			}
			return "MenuActionItem: unmatched"
		default:
			if e.Pattern != "" {
				return "Component: " + e.Pattern
			}
			return "Component: unmatched"
		}
	case discord.ModalSubmitInteraction:
		if e.Pattern != "" {
			return "ModalSubmit: " + e.Pattern
		}
		return "ModalSubmit: unmatched"
	default:
		return "Unknown"
	}
}
