// One length-prefixed HEVC track per decoder. FFmpeg owns all reference
// pictures. The worker copies the visible rows before receiving another frame.
#include <emscripten.h>
#include <string.h>

#include "libavcodec/avcodec.h"
#include "libavutil/log.h"
#include "libavutil/mem.h"

// Keep the small module's limits independent of the threaded decoder. A
// 64-line coding block can extend below the last visible row.
#ifdef __EMSCRIPTEN_PTHREADS__
#define MAX_WIDTH 3840
#define MAX_CODED_HEIGHT 2176
#define MAX_VISIBLE_HEIGHT 2160
#else
#define MAX_WIDTH 1920
#define MAX_CODED_HEIGHT 1088
#define MAX_VISIBLE_HEIGHT 1080
#endif

typedef struct {
  AVCodecContext *codec;
  AVPacket *packet;
  AVFrame *frame;
  int width;
#ifdef __EMSCRIPTEN_PTHREADS__
  int defer_sao;
#endif
  int height;
} HevcDecoder;

EMSCRIPTEN_KEEPALIVE
void hevc_close(HevcDecoder *d) {
  if (!d) return;
  av_frame_free(&d->frame);
  av_packet_free(&d->packet);
  avcodec_free_context(&d->codec);
  av_free(d);
}

static int bit_depth(int format) {
  if (format == AV_PIX_FMT_YUV420P10LE) return 10;
  if (format == AV_PIX_FMT_YUV420P || format == AV_PIX_FMT_YUVJ420P) return 8;
  return 0;
}

// In-band parameter sets may change after open. Check coded dimensions at
// allocation as well as the cropped dimensions when the picture is delivered.
static int get_buffer(AVCodecContext *codec, AVFrame *frame, int flags) {
  if (!bit_depth(frame->format) || frame->width > MAX_WIDTH || frame->height > MAX_CODED_HEIGHT)
    return AVERROR_INVALIDDATA;
  return avcodec_default_get_buffer2(codec, frame, flags);
}

EMSCRIPTEN_KEEPALIVE
HevcDecoder *hevc_open(const uint8_t *config, int size, int width, int height) {
  if (!config || size < 23 || size > 1024 * 1024) return NULL;
  av_log_set_level(AV_LOG_QUIET);
  const AVCodec *codec = avcodec_find_decoder(AV_CODEC_ID_HEVC);
  if (!codec) return NULL;
  HevcDecoder *d = av_mallocz(sizeof(*d));
  if (!d) return NULL;
  d->codec = avcodec_alloc_context3(codec);
  d->packet = av_packet_alloc();
  d->frame = av_frame_alloc();
  AVCodecContext *ctx = d->codec;
  if (!ctx || !d->packet || !d->frame) goto fail;
#ifdef __EMSCRIPTEN_PTHREADS__
  ctx->thread_count = SILO_HEVC_THREADS;
  ctx->thread_type = FF_THREAD_FRAME;
#else
  ctx->thread_count = 1;
#endif
  ctx->max_pixels = MAX_WIDTH * MAX_CODED_HEIGHT;
  ctx->get_buffer2 = get_buffer;
  // The worker copies visible rows byte by byte. Preserve exact left crops
  // even when the first sample is not aligned for SIMD loads.
  ctx->flags |= AV_CODEC_FLAG_UNALIGNED;
  ctx->err_recognition = AV_EF_EXPLODE;
  ctx->pkt_timebase = (AVRational){1, 1000000};
  ctx->extradata = av_mallocz(size + AV_INPUT_BUFFER_PADDING_SIZE);
  if (!ctx->extradata) goto fail;
  memcpy(ctx->extradata, config, size);
  ctx->extradata_size = size;
  if (avcodec_open2(ctx, codec, NULL) < 0 || !bit_depth(ctx->pix_fmt) ||
      ctx->coded_width > MAX_WIDTH || ctx->coded_height > MAX_CODED_HEIGHT ||
      ctx->width <= 0 || ctx->height <= 0 || ctx->height > MAX_VISIBLE_HEIGHT ||
      ctx->width != width || (ctx->height != height &&
          !(height == MAX_CODED_HEIGHT && ctx->height == MAX_VISIBLE_HEIGHT)))
    goto fail;
#ifdef __EMSCRIPTEN_PTHREADS__
  if (ctx->active_thread_type != FF_THREAD_FRAME || ctx->thread_count != SILO_HEVC_THREADS)
    goto fail;
#endif
  d->width = ctx->width;
  d->height = ctx->height;
  return d;
fail:
  hevc_close(d);
  return NULL;
}

EMSCRIPTEN_KEEPALIVE
uint8_t *hevc_packet_buffer(HevcDecoder *d, int size) {
  if (size <= 0 || size > 8 * 1024 * 1024) return NULL;
  if (av_new_packet(d->packet, size) < 0) return NULL;
  return d->packet->data;
}

EMSCRIPTEN_KEEPALIVE
int hevc_send(HevcDecoder *d, double pts_us, double duration_us) {
  d->packet->pts = (int64_t)pts_us;
  d->packet->duration = (int64_t)duration_us;
#ifdef __EMSCRIPTEN_PTHREADS__
  // Snapshot the choice per packet before hand-off to a frame thread.
  d->packet->opaque = d->defer_sao ? d : NULL;
#endif
  int ret = avcodec_send_packet(d->codec, d->packet);
  av_packet_unref(d->packet);
  return ret;
}

EMSCRIPTEN_KEEPALIVE
int hevc_drain(HevcDecoder *d) { return avcodec_send_packet(d->codec, NULL); }

EMSCRIPTEN_KEEPALIVE
int hevc_receive(HevcDecoder *d) {
  AVFrame *frame = d->frame;
  int ret = avcodec_receive_frame(d->codec, frame);
  if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) return 0;
  if (ret < 0) return ret;
  if (!bit_depth(frame->format) || frame->width != d->width || frame->height != d->height ||
      frame->pts == AV_NOPTS_VALUE || frame->decode_error_flags || (frame->flags & AV_FRAME_FLAG_CORRUPT))
    return AVERROR_INVALIDDATA;
#ifdef __EMSCRIPTEN_PTHREADS__
  if (frame->opaque_ref) {
    if (frame->opaque_ref->size < 4) return AVERROR_INVALIDDATA;
    const int shift = frame->opaque_ref->data[0];
    if (shift < 4 || shift > 6) return AVERROR_INVALIDDATA;
    const int cols = (d->width + (1 << shift) - 1) >> shift;
    const int rows = (d->height + (1 << shift) - 1) >> shift;
    if (frame->opaque_ref->size != 4 + 24 * cols * rows) return AVERROR_INVALIDDATA;
  }
#endif
  return bit_depth(frame->format);
}

#ifdef __EMSCRIPTEN_PTHREADS__
EMSCRIPTEN_KEEPALIVE
void hevc_set_defer_sao(HevcDecoder *d, int enabled) { d->defer_sao = !!enabled; }
EMSCRIPTEN_KEEPALIVE
uint8_t *hevc_sao(HevcDecoder *d) {
  return d->frame->opaque_ref ? d->frame->opaque_ref->data + 4 : NULL;
}
EMSCRIPTEN_KEEPALIVE
int hevc_sao_log2_ctb_size(HevcDecoder *d) {
  return d->frame->opaque_ref ? d->frame->opaque_ref->data[0] : 0;
}
#endif

EMSCRIPTEN_KEEPALIVE
int hevc_height(HevcDecoder *d) { return d->height; }
EMSCRIPTEN_KEEPALIVE
double hevc_pts(HevcDecoder *d) { return d->frame->pts; }
EMSCRIPTEN_KEEPALIVE
double hevc_duration(HevcDecoder *d) { return d->frame->duration; }
EMSCRIPTEN_KEEPALIVE
int hevc_range(HevcDecoder *d) { return d->frame->color_range; }
EMSCRIPTEN_KEEPALIVE
uint8_t *hevc_plane(HevcDecoder *d, int i) { return d->frame->data[i]; }
EMSCRIPTEN_KEEPALIVE
int hevc_stride(HevcDecoder *d, int i) { return d->frame->linesize[i]; }
