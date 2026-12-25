// PicSqueeze Intel oneVPL helper DLL.
//
// The Go application calls libvpl.dll through this small C shim because the
// oneVPL structures are large and ABI-sensitive. Everything is resolved at
// runtime, so the helper has no link-time dependency on oneVPL.
//
// Exports:
//   int psvpl_probe(const wchar_t* dllPath, int allowSoftware, char* err, int errCap)
//   int psvpl_encode_jpeg(const wchar_t* dllPath, int allowSoftware,
//                         const unsigned char* rgbx, int width, int height,
//                         int quality, unsigned char** out, size_t* outLen,
//                         char* err, int errCap)
//   void psvpl_free(void* p)

#include <windows.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "vpl/mfx.h"

typedef mfxLoader (MFX_CDECL *PFN_MFXLoad)(void);
typedef void (MFX_CDECL *PFN_MFXUnload)(mfxLoader);
typedef mfxConfig (MFX_CDECL *PFN_MFXCreateConfig)(mfxLoader);
typedef mfxStatus (MFX_CDECL *PFN_MFXSetConfigFilterProperty)(mfxConfig, const mfxU8*, mfxVariant);
typedef mfxStatus (MFX_CDECL *PFN_MFXCreateSession)(mfxLoader, mfxU32, mfxSession*);
typedef mfxStatus (MFX_CDECL *PFN_MFXClose)(mfxSession);
typedef mfxStatus (MFX_CDECL *PFN_EncodeInit)(mfxSession, mfxVideoParam*);
typedef mfxStatus (MFX_CDECL *PFN_EncodeClose)(mfxSession);
typedef mfxStatus (MFX_CDECL *PFN_EncodeFrameAsync)(mfxSession, mfxEncodeCtrl*, mfxFrameSurface1*, mfxBitstream*, mfxSyncPoint*);
typedef mfxStatus (MFX_CDECL *PFN_SyncOperation)(mfxSession, mfxSyncPoint, mfxU32);
typedef mfxStatus (MFX_CDECL *PFN_GetSurfaceForEncode)(mfxSession, mfxFrameSurface1**);

typedef struct {
    HMODULE module;
    PFN_MFXLoad Load;
    PFN_MFXUnload Unload;
    PFN_MFXCreateConfig CreateConfig;
    PFN_MFXSetConfigFilterProperty SetFilter;
    PFN_MFXCreateSession CreateSession;
    PFN_MFXClose Close;
    PFN_EncodeInit EncodeInit;
    PFN_EncodeClose EncodeClose;
    PFN_EncodeFrameAsync EncodeFrameAsync;
    PFN_SyncOperation SyncOperation;
    PFN_GetSurfaceForEncode GetSurfaceForEncode;
} VplApi;

static VplApi g_api;
static SRWLOCK g_api_lock = SRWLOCK_INIT;

static void set_err(char* err, int cap, const char* msg) {
    if (!err || cap <= 0) return;
    strncpy(err, msg, (size_t)cap - 1);
    err[cap - 1] = 0;
}

static int load_api(const wchar_t* dll_path, char* err, int err_cap) {
    AcquireSRWLockExclusive(&g_api_lock);
    if (g_api.module != NULL) {
        ReleaseSRWLockExclusive(&g_api_lock);
        return 1;
    }
    HMODULE module = LoadLibraryExW(dll_path, NULL,
        LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS);
    if (!module) {
        char buf[160];
        snprintf(buf, sizeof(buf), "LoadLibraryExW(libvpl.dll) failed (error %lu)", GetLastError());
        set_err(err, err_cap, buf);
        ReleaseSRWLockExclusive(&g_api_lock);
        return 0;
    }
#define LOAD_PROC(field, type, name) \
    g_api.field = (type)GetProcAddress(module, name); \
    if (!g_api.field) { \
        set_err(err, err_cap, "oneVPL dispatcher is missing " name); \
        FreeLibrary(module); \
        g_api.field = NULL; \
        ReleaseSRWLockExclusive(&g_api_lock); \
        return 0; \
    }
    LOAD_PROC(Load, PFN_MFXLoad, "MFXLoad");
    LOAD_PROC(Unload, PFN_MFXUnload, "MFXUnload");
    LOAD_PROC(CreateConfig, PFN_MFXCreateConfig, "MFXCreateConfig");
    LOAD_PROC(SetFilter, PFN_MFXSetConfigFilterProperty, "MFXSetConfigFilterProperty");
    LOAD_PROC(CreateSession, PFN_MFXCreateSession, "MFXCreateSession");
    LOAD_PROC(Close, PFN_MFXClose, "MFXClose");
    LOAD_PROC(EncodeInit, PFN_EncodeInit, "MFXVideoENCODE_Init");
    LOAD_PROC(EncodeClose, PFN_EncodeClose, "MFXVideoENCODE_Close");
    LOAD_PROC(EncodeFrameAsync, PFN_EncodeFrameAsync, "MFXVideoENCODE_EncodeFrameAsync");
    LOAD_PROC(SyncOperation, PFN_SyncOperation, "MFXVideoCORE_SyncOperation");
    LOAD_PROC(GetSurfaceForEncode, PFN_GetSurfaceForEncode, "MFXMemory_GetSurfaceForEncode");
#undef LOAD_PROC
    g_api.module = module;
    ReleaseSRWLockExclusive(&g_api_lock);
    return 1;
}

static int add_filter(mfxLoader loader, const char* name, mfxU32 value, char* err, int err_cap) {
    mfxConfig cfg = g_api.CreateConfig(loader);
    if (!cfg) {
        set_err(err, err_cap, "MFXCreateConfig failed");
        return 0;
    }
    mfxVariant var;
    memset(&var, 0, sizeof(var));
    var.Type = MFX_VARIANT_TYPE_U32;
    var.Data.U32 = value;
    mfxStatus st = g_api.SetFilter(cfg, (const mfxU8*)name, var);
    if (st < 0) {
        char buf[160];
        snprintf(buf, sizeof(buf), "MFXSetConfigFilterProperty(%s) failed: %d", name, (int)st);
        set_err(err, err_cap, buf);
        return 0;
    }
    return 1;
}

// Open a oneVPL session containing a JPEG encoder. allowSoftware=0 restricts
// the dispatcher to hardware (Quick Sync) implementations.
static int open_session(const wchar_t* dll_path, int allow_software,
                        mfxLoader* out_loader, mfxSession* out_session,
                        char* err, int err_cap) {
    if (!load_api(dll_path, err, err_cap)) return 0;
    mfxLoader loader = g_api.Load();
    if (!loader) {
        set_err(err, err_cap, "MFXLoad failed: no oneVPL implementation found");
        return 0;
    }
    if (!allow_software) {
        if (!add_filter(loader, "mfxImplDescription.Impl", MFX_IMPL_TYPE_HARDWARE, err, err_cap)) {
            g_api.Unload(loader);
            return 0;
        }
    }
    if (!add_filter(loader, "mfxImplDescription.mfxEncoderDescription.encoder.CodecID", MFX_CODEC_JPEG, err, err_cap)) {
        g_api.Unload(loader);
        return 0;
    }
    mfxSession session = NULL;
    mfxStatus st = g_api.CreateSession(loader, 0, &session);
    if (st < 0 || !session) {
        char buf[160];
        snprintf(buf, sizeof(buf), "MFXCreateSession failed: %d (no hardware JPEG encoder?)", (int)st);
        set_err(err, err_cap, buf);
        g_api.Unload(loader);
        return 0;
    }
    *out_loader = loader;
    *out_session = session;
    return 1;
}

#define VPL_MAX_SESSIONS 4
#define VPL_MAX_RETAINED_BS (32u * 1024u * 1024u)

typedef struct {
    mfxLoader loader;
    mfxSession session;
    int allow_software;
    int encoder_open;
    int enc_crop_w;
    int enc_crop_h;
    int enc_quality;
    unsigned char* bs_buf;
    size_t bs_cap;
    int in_use;
} VplSlot;

static SRWLOCK g_pool_lock = SRWLOCK_INIT;
static VplSlot g_slots[VPL_MAX_SESSIONS];

static void close_slot_resources(VplSlot* slot) {
    if (slot->encoder_open && slot->session) {
        g_api.EncodeClose(slot->session);
        slot->encoder_open = 0;
    }
    if (slot->session && g_api.Close) {
        g_api.Close(slot->session);
        slot->session = NULL;
    }
    if (slot->loader && g_api.Unload) {
        g_api.Unload(slot->loader);
        slot->loader = NULL;
    }
    if (slot->bs_buf) {
        free(slot->bs_buf);
        slot->bs_buf = NULL;
        slot->bs_cap = 0;
    }
    slot->enc_crop_w = 0;
    slot->enc_crop_h = 0;
    slot->enc_quality = 0;
}

// Acquire a pooled oneVPL session. Returns:
//   0 = acquired (*out_slot != NULL)
//   2 = all slots busy (caller should fall back to CPU without error)
//   1 = failed to open a session (err populated)
static int acquire_slot(const wchar_t* dll_path, int allow_software,
                        VplSlot** out_slot, char* err, int err_cap) {
    *out_slot = NULL;
    if (!load_api(dll_path, err, err_cap)) return 1;

    int chosen = -1;
    int need_open = 0;
    int need_close = 0;
    mfxLoader old_loader = NULL;
    mfxSession old_session = NULL;
    int old_enc_open = 0;
    unsigned char* old_bs = NULL;

    AcquireSRWLockExclusive(&g_pool_lock);
    for (int i = 0; i < VPL_MAX_SESSIONS; i++) {
        if (!g_slots[i].in_use && g_slots[i].loader != NULL && g_slots[i].allow_software == allow_software) {
            g_slots[i].in_use = 1;
            chosen = i;
            break;
        }
    }
    if (chosen < 0) {
        for (int i = 0; i < VPL_MAX_SESSIONS; i++) {
            if (!g_slots[i].in_use && g_slots[i].loader == NULL) {
                g_slots[i].in_use = 1;
                chosen = i;
                need_open = 1;
                break;
            }
        }
    }
    if (chosen < 0) {
        for (int i = 0; i < VPL_MAX_SESSIONS; i++) {
            if (!g_slots[i].in_use) {
                g_slots[i].in_use = 1;
                chosen = i;
                need_close = 1;
                need_open = 1;
                old_loader = g_slots[i].loader;
                old_session = g_slots[i].session;
                old_enc_open = g_slots[i].encoder_open;
                old_bs = g_slots[i].bs_buf;
                g_slots[i].loader = NULL;
                g_slots[i].session = NULL;
                g_slots[i].encoder_open = 0;
                g_slots[i].enc_crop_w = 0;
                g_slots[i].enc_crop_h = 0;
                g_slots[i].enc_quality = 0;
                g_slots[i].bs_buf = NULL;
                g_slots[i].bs_cap = 0;
                break;
            }
        }
    }
    ReleaseSRWLockExclusive(&g_pool_lock);

    if (chosen < 0) {
        return 2;
    }
    if (need_close) {
        if (old_enc_open && old_session) g_api.EncodeClose(old_session);
        if (old_session && g_api.Close) g_api.Close(old_session);
        if (old_loader && g_api.Unload) g_api.Unload(old_loader);
        if (old_bs) free(old_bs);
    }
    VplSlot* slot = &g_slots[chosen];
    if (need_open) {
        mfxLoader loader = NULL;
        mfxSession session = NULL;
        if (!open_session(dll_path, allow_software, &loader, &session, err, err_cap)) {
            AcquireSRWLockExclusive(&g_pool_lock);
            slot->in_use = 0;
            ReleaseSRWLockExclusive(&g_pool_lock);
            return 1;
        }
        slot->loader = loader;
        slot->session = session;
        slot->allow_software = allow_software;
        slot->encoder_open = 0;
        slot->enc_crop_w = 0;
        slot->enc_crop_h = 0;
        slot->enc_quality = 0;
    }
    *out_slot = slot;
    return 0;
}

static void release_slot(VplSlot* slot, int destroy) {
    if (!slot) return;
    if (destroy) {
        close_slot_resources(slot);
    } else if (slot->bs_cap > VPL_MAX_RETAINED_BS && slot->bs_buf) {
        free(slot->bs_buf);
        slot->bs_buf = NULL;
        slot->bs_cap = 0;
    }
    AcquireSRWLockExclusive(&g_pool_lock);
    slot->in_use = 0;
    ReleaseSRWLockExclusive(&g_pool_lock);
}

__declspec(dllexport) int psvpl_probe(const wchar_t* dll_path, int allow_software, char* err, int err_cap) {
    mfxLoader loader = NULL;
    mfxSession session = NULL;
    if (!open_session(dll_path, allow_software, &loader, &session, err, err_cap)) return 0;
    g_api.Close(session);
    g_api.Unload(loader);
    return 1;
}

static inline unsigned char clamp_u8(int v) {
    return (unsigned char)((unsigned)v > 255u ? (v < 0 ? 0 : 255) : v);
}

static inline int y_from_bgr(int B, int G, int R) {
    return (77 * R + 150 * G + 29 * B + 128) >> 8;
}

static inline int cb_from_bgr(int B, int G, int R) {
    return ((-43 * R - 85 * G + 128 * B + 128) >> 8) + 128;
}

static inline int cr_from_bgr(int B, int G, int R) {
    return ((128 * R - 107 * G - 21 * B + 128) >> 8) + 128;
}

// Convert BGRA/RGBX pixels to YUV 4:2:0 and copy them into a mapped encoder
// surface. Software oneVPL uses I420 surfaces; hardware Quick Sync uses NV12.
// Interior 2x2 blocks run branchlessly with bit-shift averaging; only padding
// strips outside width x height are zeroed.
static int fill_yuv420_surface(mfxFrameSurface1* surface, const unsigned char* rgbx,
                               int width, int height, int allow_software) {
    mfxFrameData* data = &surface->Data;
    const int pitch = data->Pitch;
    const int surf_h = surface->Info.Height;
    if (!data->Y || pitch < width) return 0;
    if (!allow_software && !data->UV) return 0;
    if (allow_software && (!data->U || !data->V)) return 0;

    const int chroma_rows = (surf_h + 1) / 2;
    const int valid_chroma_w = (width + 1) / 2;
    const int valid_chroma_h = (height + 1) / 2;
    const int full_bw = width >> 1;
    const int full_bh = height >> 1;
    const size_t rgb_stride = (size_t)width * 4;

    // Full-range JPEG/ITU-R BT.601 YCbCr conversion from BGRX.
    for (int by = 0; by < full_bh; by++) {
        const unsigned char* r0 = rgbx + (size_t)(by * 2) * rgb_stride;
        const unsigned char* r1 = r0 + rgb_stride;
        unsigned char* y0 = data->Y + (size_t)(by * 2) * pitch;
        unsigned char* y1 = y0 + pitch;
        unsigned char* u_row = allow_software ? (data->U + (size_t)by * (pitch / 2)) : NULL;
        unsigned char* v_row = allow_software ? (data->V + (size_t)by * (pitch / 2)) : NULL;
        unsigned char* uv_row = allow_software ? NULL : (data->UV + (size_t)by * pitch);

        for (int bx = 0; bx < full_bw; bx++) {
            const unsigned char* p0 = r0 + (size_t)bx * 8;
            const unsigned char* p1 = p0 + 4;
            const unsigned char* p2 = r1 + (size_t)bx * 8;
            const unsigned char* p3 = p2 + 4;

            int b0 = p0[0], g0 = p0[1], rr0 = p0[2];
            int b1 = p1[0], g1 = p1[1], rr1 = p1[2];
            int b2 = p2[0], g2 = p2[1], rr2 = p2[2];
            int b3 = p3[0], g3 = p3[1], rr3 = p3[2];

            y0[bx * 2]     = clamp_u8(y_from_bgr(b0, g0, rr0));
            y0[bx * 2 + 1] = clamp_u8(y_from_bgr(b1, g1, rr1));
            y1[bx * 2]     = clamp_u8(y_from_bgr(b2, g2, rr2));
            y1[bx * 2 + 1] = clamp_u8(y_from_bgr(b3, g3, rr3));

            int cb_sum = clamp_u8(cb_from_bgr(b0, g0, rr0)) + clamp_u8(cb_from_bgr(b1, g1, rr1))
                       + clamp_u8(cb_from_bgr(b2, g2, rr2)) + clamp_u8(cb_from_bgr(b3, g3, rr3));
            int cr_sum = clamp_u8(cr_from_bgr(b0, g0, rr0)) + clamp_u8(cr_from_bgr(b1, g1, rr1))
                       + clamp_u8(cr_from_bgr(b2, g2, rr2)) + clamp_u8(cr_from_bgr(b3, g3, rr3));
            unsigned char Cb = (unsigned char)((cb_sum + 2) >> 2);
            unsigned char Cr = (unsigned char)((cr_sum + 2) >> 2);
            if (allow_software) {
                u_row[bx] = Cb;
                v_row[bx] = Cr;
            } else {
                uv_row[bx * 2] = Cb;
                uv_row[bx * 2 + 1] = Cr;
            }
        }
        if (width & 1) {
            const unsigned char* p0 = r0 + (size_t)full_bw * 8;
            const unsigned char* p2 = r1 + (size_t)full_bw * 8;
            y0[width - 1] = clamp_u8(y_from_bgr(p0[0], p0[1], p0[2]));
            y1[width - 1] = clamp_u8(y_from_bgr(p2[0], p2[1], p2[2]));
            int cb_sum = clamp_u8(cb_from_bgr(p0[0], p0[1], p0[2])) + clamp_u8(cb_from_bgr(p2[0], p2[1], p2[2]));
            int cr_sum = clamp_u8(cr_from_bgr(p0[0], p0[1], p0[2])) + clamp_u8(cr_from_bgr(p2[0], p2[1], p2[2]));
            unsigned char Cb = (unsigned char)((cb_sum + 1) >> 1);
            unsigned char Cr = (unsigned char)((cr_sum + 1) >> 1);
            if (allow_software) {
                u_row[full_bw] = Cb;
                v_row[full_bw] = Cr;
            } else {
                uv_row[full_bw * 2] = Cb;
                uv_row[full_bw * 2 + 1] = Cr;
            }
        }
        // Zero right-edge luma padding on interior rows if pitch > width.
        if (pitch > width) {
            memset(y0 + width, 0, (size_t)(pitch - width));
            memset(y1 + width, 0, (size_t)(pitch - width));
        }
        // Zero right-edge chroma padding if row width exceeds valid chroma samples.
        if (allow_software) {
            int c_pitch = pitch / 2;
            if (c_pitch > valid_chroma_w) {
                memset(u_row + valid_chroma_w, 0, (size_t)(c_pitch - valid_chroma_w));
                memset(v_row + valid_chroma_w, 0, (size_t)(c_pitch - valid_chroma_w));
            }
        } else if (pitch > valid_chroma_w * 2) {
            memset(uv_row + valid_chroma_w * 2, 0, (size_t)(pitch - valid_chroma_w * 2));
        }
    }

    // Odd bottom row.
    if (height & 1) {
        int by = full_bh;
        const unsigned char* r0 = rgbx + (size_t)(by * 2) * rgb_stride;
        unsigned char* y0 = data->Y + (size_t)(by * 2) * pitch;
        unsigned char* u_row = allow_software ? (data->U + (size_t)by * (pitch / 2)) : NULL;
        unsigned char* v_row = allow_software ? (data->V + (size_t)by * (pitch / 2)) : NULL;
        unsigned char* uv_row = allow_software ? NULL : (data->UV + (size_t)by * pitch);

        for (int bx = 0; bx < full_bw; bx++) {
            const unsigned char* p0 = r0 + (size_t)bx * 8;
            const unsigned char* p1 = p0 + 4;
            y0[bx * 2]     = clamp_u8(y_from_bgr(p0[0], p0[1], p0[2]));
            y0[bx * 2 + 1] = clamp_u8(y_from_bgr(p1[0], p1[1], p1[2]));
            int cb_sum = clamp_u8(cb_from_bgr(p0[0], p0[1], p0[2])) + clamp_u8(cb_from_bgr(p1[0], p1[1], p1[2]));
            int cr_sum = clamp_u8(cr_from_bgr(p0[0], p0[1], p0[2])) + clamp_u8(cr_from_bgr(p1[0], p1[1], p1[2]));
            unsigned char Cb = (unsigned char)((cb_sum + 1) >> 1);
            unsigned char Cr = (unsigned char)((cr_sum + 1) >> 1);
            if (allow_software) {
                u_row[bx] = Cb;
                v_row[bx] = Cr;
            } else {
                uv_row[bx * 2] = Cb;
                uv_row[bx * 2 + 1] = Cr;
            }
        }
        if (width & 1) {
            const unsigned char* p0 = r0 + (size_t)full_bw * 8;
            y0[width - 1] = clamp_u8(y_from_bgr(p0[0], p0[1], p0[2]));
            unsigned char Cb = clamp_u8(cb_from_bgr(p0[0], p0[1], p0[2]));
            unsigned char Cr = clamp_u8(cr_from_bgr(p0[0], p0[1], p0[2]));
            if (allow_software) {
                u_row[full_bw] = Cb;
                v_row[full_bw] = Cr;
            } else {
                uv_row[full_bw * 2] = Cb;
                uv_row[full_bw * 2 + 1] = Cr;
            }
        }
        if (pitch > width) {
            memset(y0 + width, 0, (size_t)(pitch - width));
        }
        if (allow_software) {
            int c_pitch = pitch / 2;
            if (c_pitch > valid_chroma_w) {
                memset(u_row + valid_chroma_w, 0, (size_t)(c_pitch - valid_chroma_w));
                memset(v_row + valid_chroma_w, 0, (size_t)(c_pitch - valid_chroma_w));
            }
        } else if (pitch > valid_chroma_w * 2) {
            memset(uv_row + valid_chroma_w * 2, 0, (size_t)(pitch - valid_chroma_w * 2));
        }
    }

    // Zero bottom padding rows beyond height / valid_chroma_h.
    if (surf_h > height) {
        memset(data->Y + (size_t)height * pitch, 0, (size_t)(surf_h - height) * pitch);
    }
    if (chroma_rows > valid_chroma_h) {
        size_t pad_rows = (size_t)(chroma_rows - valid_chroma_h);
        if (allow_software) {
            size_t c_pitch = (size_t)(pitch / 2);
            memset(data->U + (size_t)valid_chroma_h * c_pitch, 0, pad_rows * c_pitch);
            memset(data->V + (size_t)valid_chroma_h * c_pitch, 0, pad_rows * c_pitch);
        } else {
            memset(data->UV + (size_t)valid_chroma_h * pitch, 0, pad_rows * pitch);
        }
    }
    return 1;
}

static int ensure_bs_buffer(VplSlot* slot, size_t min_cap) {
    if (slot->bs_buf && slot->bs_cap >= min_cap) return 1;
    unsigned char* p = (unsigned char*)realloc(slot->bs_buf, min_cap);
    if (!p) return 0;
    slot->bs_buf = p;
    slot->bs_cap = min_cap;
    return 1;
}

// Encode a BGRA/RGBX (4 bytes per pixel, B,G,R,X) image as JPEG using a pooled
// oneVPL session. Returns:
//   0 = success
//   2 = pool busy (caller may fall back to CPU)
//   1 = error (err populated)
__declspec(dllexport) int psvpl_encode_jpeg(
    const wchar_t* dll_path, int allow_software,
    const unsigned char* rgbx, int width, int height, int quality,
    unsigned char** out_data, size_t* out_len,
    char* err, int err_cap) {

    if (!out_data || !out_len || !rgbx) { set_err(err, err_cap, "invalid arguments"); return 1; }
    *out_data = NULL; *out_len = 0;
    if (width < 16 || height < 16 || width > 65520 || height > 65520) {
        set_err(err, err_cap, "dimensions outside oneVPL limits"); return 1;
    }
    if (quality < 1 || quality > 100) { set_err(err, err_cap, "invalid quality"); return 1; }

    VplSlot* slot = NULL;
    int acq = acquire_slot(dll_path, allow_software, &slot, err, err_cap);
    if (acq != 0) return acq;

    int ok = 0;
    int destroy_slot = 0;
    mfxSession session = slot->session;
    mfxFrameSurface1* surface = NULL;
    mfxBitstream bs_out;
    mfxSyncPoint syncp = NULL;
    memset(&bs_out, 0, sizeof(bs_out));

    if (!slot->encoder_open || slot->enc_crop_w != width || slot->enc_crop_h != height || slot->enc_quality != quality) {
        if (slot->encoder_open) {
            g_api.EncodeClose(session);
            slot->encoder_open = 0;
        }
        mfxVideoParam enc_params;
        memset(&enc_params, 0, sizeof(enc_params));
        enc_params.mfx.CodecId = MFX_CODEC_JPEG;
        enc_params.mfx.CodecProfile = MFX_PROFILE_JPEG_BASELINE;
        enc_params.mfx.Quality = (mfxU16)quality;
        enc_params.mfx.Interleaved = MFX_SCANTYPE_INTERLEAVED;
        enc_params.mfx.RestartInterval = 0;
        enc_params.mfx.FrameInfo.FourCC = allow_software ? MFX_FOURCC_I420 : MFX_FOURCC_NV12;
        enc_params.mfx.FrameInfo.ChromaFormat = MFX_CHROMAFORMAT_YUV420;
        enc_params.mfx.FrameInfo.Width = (mfxU16)((width + 15) & ~15);
        enc_params.mfx.FrameInfo.Height = (mfxU16)((height + 15) & ~15);
        enc_params.mfx.FrameInfo.CropX = 0;
        enc_params.mfx.FrameInfo.CropY = 0;
        enc_params.mfx.FrameInfo.CropW = (mfxU16)width;
        enc_params.mfx.FrameInfo.CropH = (mfxU16)height;
        enc_params.mfx.FrameInfo.FrameRateExtN = 30;
        enc_params.mfx.FrameInfo.FrameRateExtD = 1;
        enc_params.IOPattern = MFX_IOPATTERN_IN_SYSTEM_MEMORY;

        mfxStatus st = g_api.EncodeInit(session, &enc_params);
        if (st < 0) {
            char buf[160]; snprintf(buf, sizeof(buf), "MFXVideoENCODE_Init failed: %d", (int)st);
            set_err(err, err_cap, buf); goto done;
        }
        slot->encoder_open = 1;
        slot->enc_crop_w = width;
        slot->enc_crop_h = height;
        slot->enc_quality = quality;
    }

    mfxStatus st = g_api.GetSurfaceForEncode(session, &surface);
    if (st < 0 || !surface) {
        char buf[160]; snprintf(buf, sizeof(buf), "MFXMemory_GetSurfaceForEncode failed: %d", (int)st);
        set_err(err, err_cap, buf); destroy_slot = 1; goto done;
    }
    if (!surface->FrameInterface || !surface->FrameInterface->Map) {
        set_err(err, err_cap, "encoder surface has no Map interface"); goto done;
    }
    st = surface->FrameInterface->Map(surface, MFX_MAP_WRITE);
    if (st < 0) {
        char buf[160]; snprintf(buf, sizeof(buf), "mfxFrameSurfaceInterface::Map failed: %d", (int)st);
        set_err(err, err_cap, buf); goto done;
    }
    if (!fill_yuv420_surface(surface, rgbx, width, height, allow_software)) {
        surface->FrameInterface->Unmap(surface);
        set_err(err, err_cap, "unexpected YUV encoder surface layout"); goto done;
    }
    st = surface->FrameInterface->Unmap(surface);
    if (st < 0) {
        char buf[160]; snprintf(buf, sizeof(buf), "mfxFrameSurfaceInterface::Unmap failed: %d", (int)st);
        set_err(err, err_cap, buf); goto done;
    }

    size_t want_cap = (size_t)width * (size_t)height / 2 + 256u * 1024u;
    if (want_cap < 1024u * 1024u) want_cap = 1024u * 1024u;
    if (!ensure_bs_buffer(slot, want_cap)) {
        set_err(err, err_cap, "out of memory for bitstream"); goto done;
    }
    bs_out.Data = slot->bs_buf;
    bs_out.MaxLength = (mfxU32)(slot->bs_cap > 0xFFFFFF00u ? 0xFFFFFF00u : slot->bs_cap);

    for (int attempt = 0; attempt < 100; attempt++) {
        syncp = NULL;
        st = g_api.EncodeFrameAsync(session, NULL, surface, &bs_out, &syncp);
        if (st == MFX_ERR_NOT_ENOUGH_BUFFER) {
            size_t newcap = slot->bs_cap * 2;
            if (!ensure_bs_buffer(slot, newcap)) {
                set_err(err, err_cap, "out of memory for larger bitstream"); goto done;
            }
            bs_out.Data = slot->bs_buf;
            bs_out.MaxLength = (mfxU32)(slot->bs_cap > 0xFFFFFF00u ? 0xFFFFFF00u : slot->bs_cap);
            continue;
        }
        if (st == MFX_WRN_DEVICE_BUSY) { Sleep(1); continue; }
        break;
    }
    // Still-image encoders may buffer the only input frame until a draining
    // call with a NULL surface is submitted.
    if (st == MFX_ERR_MORE_DATA || (st >= 0 && !syncp)) {
        for (int attempt = 0; attempt < 100; attempt++) {
            syncp = NULL;
            st = g_api.EncodeFrameAsync(session, NULL, NULL, &bs_out, &syncp);
            if (st == MFX_ERR_NOT_ENOUGH_BUFFER) {
                size_t newcap = slot->bs_cap * 2;
                if (!ensure_bs_buffer(slot, newcap)) {
                    set_err(err, err_cap, "out of memory for larger bitstream"); goto done;
                }
                bs_out.Data = slot->bs_buf;
                bs_out.MaxLength = (mfxU32)(slot->bs_cap > 0xFFFFFF00u ? 0xFFFFFF00u : slot->bs_cap);
                continue;
            }
            if (st == MFX_WRN_DEVICE_BUSY) { Sleep(1); continue; }
            break;
        }
    }
    if (st < 0) {
        char buf[160]; snprintf(buf, sizeof(buf), "MFXVideoENCODE_EncodeFrameAsync failed: %d", (int)st);
        set_err(err, err_cap, buf); destroy_slot = 1; goto done;
    }
    if (!syncp) { set_err(err, err_cap, "oneVPL encoder returned no sync point"); destroy_slot = 1; goto done; }
    for (int attempt = 0; attempt < 100; attempt++) {
        st = g_api.SyncOperation(session, syncp, 1000);
        if (st == MFX_WRN_IN_EXECUTION) continue;
        if (st < 0) {
            char buf[160]; snprintf(buf, sizeof(buf), "encode sync failed: %d", (int)st);
            set_err(err, err_cap, buf); destroy_slot = 1; goto done;
        }
        break;
    }
    if (st == MFX_WRN_IN_EXECUTION) { set_err(err, err_cap, "encode sync timed out"); destroy_slot = 1; goto done; }
    if (bs_out.DataLength == 0) { set_err(err, err_cap, "oneVPL encoder produced zero bytes"); destroy_slot = 1; goto done; }

    unsigned char* copy = (unsigned char*)malloc(bs_out.DataLength);
    if (!copy) { set_err(err, err_cap, "out of memory for JPEG output"); goto done; }
    memcpy(copy, bs_out.Data + bs_out.DataOffset, bs_out.DataLength);
    *out_len = bs_out.DataLength;
    *out_data = copy;
    ok = 1;

done:
    if (surface && surface->FrameInterface && surface->FrameInterface->Release) {
        surface->FrameInterface->Release(surface);
    }
    if (slot->encoder_open && slot->session) {
        g_api.EncodeClose(slot->session);
        slot->encoder_open = 0;
        slot->enc_crop_w = 0;
        slot->enc_crop_h = 0;
        slot->enc_quality = 0;
    }
    release_slot(slot, destroy_slot);
    return ok ? 0 : 1;
}

__declspec(dllexport) void psvpl_free(void* p) {
    free(p);
}
