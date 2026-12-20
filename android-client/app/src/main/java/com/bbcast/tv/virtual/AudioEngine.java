// SPDX-FileCopyrightText: 2026 BB Cast contributors
// SPDX-License-Identifier: Apache-2.0
//
// Shell 身份音频引擎。以 app_process + Android shell(uid 2000) 运行，按模式分层采集系统内录：
//
//   playback（Android 13+，首选）：AudioPolicy/AudioMix 回环复制
//     （ROUTE_FLAG_LOOP_BACK|ROUTE_FLAG_RENDER），设备扬声器照常外放。
//   playback-mute（Android 13+）：只回环不渲染（ROUTE_FLAG_LOOP_BACK），
//     匹配到的播放只进引擎、不出物理扬声器；虚拟屏远程观看时用它屏蔽本机外放。
//     注意作用域是全系统匹配 usage 的播放，不是只限虚拟屏上的 App。
//     shell 在 Android 13 才拿到 MODIFY_AUDIO_ROUTING，所以这条路不能往低版本套。
//     App 可通过 capture policy opt-out，这类 App 会静音（平台限制，无法绕过）。
//   output（Android 11+）：AudioRecord(REMOTE_SUBMIX) 抓整机输出，覆盖面最全，
//     但声音被重定向、设备本机静音。Android 11 需前台 workaround，12+ 给 Builder 设置 shell context。
//   legacy（Android 6–10 best-effort）：与 playback 相同的 AudioPolicy 回环，
//     仅当该机型 OEM 给 shell 授予了 MODIFY_AUDIO_ROUTING + CAPTURE_AUDIO_OUTPUT 时才可能成功；
//     先探测权限、缺了立刻失败回退，不假装支持。
//
// 相关隐藏 API 全部走反射。AudioRecord 一律由 AudioPolicy.createAudioRecordSink(mix) 创建，
// 不手拼 addr= tag（policy registration 与 mix registration 不是同一个字符串，手拼必然绑错 mix）。
//
// 协议（本机 TCP，单客户端，与 VirtualEngine 一致）：
//   app -> engine: byte 0 + UTF token，随后可发一个字节 'Q' 表示退出
//   engine -> app: [type:byte][flags:byte][len:int][payload]
//     type 9 = hello JSON {"ok":bool,"mode":"playback|playback-mute|output|legacy","reason":"...",
//                          "sampleRate":48000,"channels":1,"encoding":"pcm16"}
//              hello 必须是客户端收到的第一个包；hello 前的日志先缓存、hello 后再发。
//              ok=false 时 reason 给出稳定失败码，引擎发完 hello 即退出，客户端据此回退下一层。
//     type 1 = PCM16LE 单声道帧（引擎内把立体声下混，下游网页/录音都是单声道）
//     type 8 = 日志文本
package com.bbcast.tv.virtual;

import android.app.ActivityManager;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.media.AudioAttributes;
import android.media.AudioFormat;
import android.media.AudioManager;
import android.media.AudioRecord;
import android.os.Build;
import android.os.Looper;
import android.os.Process;
import android.util.Log;

import org.json.JSONObject;

import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;

public final class AudioEngine {
    private static final String TAG = "BBAudioEngine";
    private static final int TYPE_FRAME = 1;
    private static final int TYPE_LOG = 8;
    private static final int TYPE_HELLO = 9;

    private static final int SR = 48000;
    private static final int REMOTE_SUBMIX = 8; // MediaRecorder.AudioSource.REMOTE_SUBMIX
    private static final String PERM_CAPTURE_AUDIO_OUTPUT = "android.permission.CAPTURE_AUDIO_OUTPUT";
    private static final String PERM_MODIFY_AUDIO_ROUTING = "android.permission.MODIFY_AUDIO_ROUTING";

    private final Context context;
    private final Socket socket;
    private final DataOutputStream out;
    private final DataInputStream in;
    private final String mode;
    private volatile boolean closed = false;
    private boolean helloSent = false;
    private final List<String> pendingLogs = new ArrayList<>();
    private AudioRecord rec;
    private Object audioPolicy; // android.media.audiopolicy.AudioPolicy
    private AudioManager audioManager;

    private static final class SetupResult {
        final boolean ok;
        final String reason;
        final String detail;

        private SetupResult(boolean ok, String reason, String detail) {
            this.ok = ok;
            this.reason = reason;
            this.detail = detail;
        }

        static SetupResult ok() {
            return new SetupResult(true, "", "");
        }

        static SetupResult fail(String reason, String detail) {
            return new SetupResult(false, reason, detail == null ? "" : detail);
        }
    }

    public static void main(String[] args) {
        int exitCode = 0;
        try {
            if (Process.myUid() != 2000) throw new SecurityException("shell identity required");
            if (args.length < 2) throw new IllegalArgumentException("usage: port token [uid] [mode]");
            int port = Integer.parseInt(args[0]);
            String token = args[1];
            String mode = args.length >= 4 ? args[3] : defaultMode();
            if (!"playback".equals(mode) && !"playback-mute".equals(mode) && !"output".equals(mode) && !"legacy".equals(mode)) {
                throw new IllegalArgumentException("unknown mode: " + mode);
            }
            if (port < 1024 || port > 65535) throw new IllegalArgumentException("invalid port");

            Looper.prepareMainLooper();
            Context context = ShellContext.create();

            ServerSocket server = new ServerSocket();
            server.setReuseAddress(true);
            server.bind(new InetSocketAddress(InetAddress.getByName("127.0.0.1"), port), 1);
            server.setSoTimeout(20000);
            Socket s = server.accept();
            // 单客户端：accept 后立刻关监听，避免客户端重试连进 backlog 后干等超时。
            try { server.close(); } catch (Throwable ignored) {}
            s.setTcpNoDelay(true);
            s.setSoTimeout(5000);
            DataInputStream in = new DataInputStream(s.getInputStream());
            DataOutputStream out = new DataOutputStream(s.getOutputStream());
            int hello = in.readUnsignedByte();
            if (hello != 0 || !token.equals(in.readUTF())) throw new SecurityException("bad client token");
            s.setSoTimeout(0);

            AudioEngine engine = new AudioEngine(context, s, in, out, mode);
            if (engine.start()) {
                engine.waitClose();
            } else {
                exitCode = 2;
            }
        } catch (Throwable t) {
            Log.e(TAG, "engine stopped", t);
            System.out.println("[AudioEngine] engine stopped: " + t);
            exitCode = 1;
        }
        // 不用 System.exit：旧版本 Android 会把 exit callstack 打进日志，污染排障信息。
        if (exitCode != 0) Log.w(TAG, "engine exit code=" + exitCode);
        Process.killProcess(Process.myPid());
    }

    private static String defaultMode() {
        int sdk = Build.VERSION.SDK_INT;
        if (sdk >= 33) return "playback";
        if (sdk >= 30) return "output";
        return "legacy";
    }

    private AudioEngine(Context context, Socket socket, DataInputStream in, DataOutputStream out, String mode) {
        this.context = context;
        this.socket = socket;
        this.in = in;
        this.out = out;
        this.mode = mode;
    }

    /** 返回 true 表示采集已真正进入 RECORDING；false 时 hello 已带失败原因发出，调用方直接退出。 */
    private boolean start() throws Exception {
        SetupResult result = setupAudio();
        JSONObject hello = new JSONObject()
                .put("ok", result.ok)
                .put("mode", mode)
                .put("reason", result.reason)
                .put("detail", result.detail)
                .put("sampleRate", SR)
                .put("channels", 1)
                .put("encoding", "pcm16");
        // hello 必须是第一个包：先发 hello，再把 setup 期间缓存的日志补发出去。
        synchronized (this) {
            sendLocked(TYPE_HELLO, 0, hello.toString().getBytes(StandardCharsets.UTF_8));
            helloSent = true;
            for (String msg : pendingLogs) {
                sendLocked(TYPE_LOG, 0, msg.getBytes(StandardCharsets.UTF_8));
            }
            pendingLogs.clear();
        }
        if (!result.ok) {
            log("audio engine failed mode=" + mode + " reason=" + result.reason + " detail=" + result.detail);
            shutdown();
            return false;
        }
        log("audio engine ready mode=" + mode + " sr=" + SR + " ch=1(mono downmix)");
        Thread reader = new Thread(this::readLoop, "bb-audio-read");
        reader.setDaemon(true);
        reader.start();
        return true;
    }

    private SetupResult setupAudio() {
        try {
            audioManager = (AudioManager) context.getSystemService(Context.AUDIO_SERVICE);
            if (audioManager == null) return SetupResult.fail("no_audio_manager", "");
            int sdk = Build.VERSION.SDK_INT;
            switch (mode) {
                case "playback":
                case "playback-mute":
                    if (sdk < 33) return SetupResult.fail("playback_requires_android13", "sdk=" + sdk);
                    return setupPolicyCapture(true, "playback".equals(mode));
                case "output":
                    if (sdk < 30) return SetupResult.fail("output_requires_android11", "sdk=" + sdk);
                    return setupOutputCapture();
                default: // legacy
                    return setupPolicyCapture(false, true);
            }
        } catch (Throwable t) {
            Log.e(TAG, "setupAudio failed", t);
            return SetupResult.fail("setup_failed", describe(t));
        }
    }

    /**
     * AudioPolicy 回环复制（playback / legacy 共用）。
     * expanded=true 时匹配更广的 usage（含通知/闹钟/assistant/语音通信），仅 Android 13+ 使用；
     * legacy 只用低版本就存在的 usage，避免未知 usage 让整条规则被拒。
     * renderToDevice=false 时只回环不渲染，匹配播放不出物理扬声器（屏蔽外放）。
     */
    private SetupResult setupPolicyCapture(boolean expanded, boolean renderToDevice) {
        String missing = missingPermission(PERM_MODIFY_AUDIO_ROUTING, PERM_CAPTURE_AUDIO_OUTPUT);
        if (missing != null) {
            log("shell missing permission: " + missing);
            return SetupResult.fail("no_permission", missing);
        }
        try {
            Class<?> amrCls = Class.forName("android.media.audiopolicy.AudioMixingRule");
            Class<?> amrBCls = Class.forName("android.media.audiopolicy.AudioMixingRule$Builder");
            Object amrB = amrBCls.getConstructor().newInstance();

            // 目标 mix 角色：只抓“播放者”，不抓录音者（部分版本才有此方法）。
            try {
                int players = staticIntField(amrCls, "MIX_ROLE_PLAYERS", 1);
                amrBCls.getMethod("setTargetMixRole", int.class).invoke(amrB, players);
            } catch (NoSuchMethodException ignored) {
                log("setTargetMixRole not available on this version");
            }

            int ruleMatchUsage = staticIntField(amrCls, "RULE_MATCH_ATTRIBUTE_USAGE", 0x0001);
            Method addMixRule = findMethod(amrBCls, "addMixRule", int.class, Object.class);
            Method addRule = addMixRule == null
                    ? amrBCls.getMethod("addRule", AudioAttributes.class, int.class) : null;
            for (int usage : usages(expanded)) {
                AudioAttributes aa = new AudioAttributes.Builder().setUsage(usage).build();
                if (addMixRule != null) {
                    addMixRule.invoke(amrB, ruleMatchUsage, aa);
                } else {
                    addRule.invoke(amrB, aa, ruleMatchUsage);
                }
            }

            // 必须在 build() 前调用，build 后调用无效。
            try {
                amrBCls.getMethod("voiceCommunicationCaptureAllowed", boolean.class).invoke(amrB, true);
            } catch (NoSuchMethodException ignored) {
                log("voiceCommunicationCaptureAllowed not available on this version");
            }
            // shell 有 CAPTURE_AUDIO_OUTPUT：特权捕获绕过源 App opt-out，
            // 否则 opt-out 应用在 playback/playback-mute 下恒全零。
            try {
                amrBCls.getMethod("allowPrivilegedPlaybackCapture", boolean.class).invoke(amrB, true);
                log("allowPrivilegedPlaybackCapture=true");
            } catch (Throwable e) {
                log("allowPrivilegedPlaybackCapture unavailable: " + describe(e));
            }
            Object mixingRule = amrBCls.getMethod("build").invoke(amrB);

            Class<?> mixCls = Class.forName("android.media.audiopolicy.AudioMix");
            Class<?> mixBCls = Class.forName("android.media.audiopolicy.AudioMix$Builder");
            Object mixB = mixBCls.getConstructor(amrCls).newInstance(mixingRule);
            AudioFormat mixFmt = new AudioFormat.Builder()
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .setSampleRate(SR)
                    .setChannelMask(AudioFormat.CHANNEL_IN_STEREO)
                    .build();
            mixBCls.getMethod("setFormat", AudioFormat.class).invoke(mixB, mixFmt);
            int routeFlags = staticIntField(mixCls, "ROUTE_FLAG_LOOP_BACK", 0x2);
            if (renderToDevice) {
                routeFlags |= staticIntField(mixCls, "ROUTE_FLAG_RENDER", 0x1);
            }
            mixBCls.getMethod("setRouteFlags", int.class).invoke(mixB, routeFlags);
            Object audioMix = mixBCls.getMethod("build").invoke(mixB);

            Class<?> policyCls = Class.forName("android.media.audiopolicy.AudioPolicy");
            Class<?> policyBCls = Class.forName("android.media.audiopolicy.AudioPolicy$Builder");
            Object policyB = policyBCls.getConstructor(Context.class).newInstance(context);
            policyBCls.getMethod("addMix", mixCls).invoke(policyB, audioMix);
            Object policy = policyBCls.getMethod("build").invoke(policyB);
            audioPolicy = policy;

            Object res = registerAudioPolicy(policyCls, policy);
            if (res instanceof Integer && (Integer) res != 0) {
                log("registerAudioPolicy failed code=" + res);
                unregisterAudioPolicy();
                return SetupResult.fail("policy_register_failed", "code=" + res);
            }
            log("registerAudioPolicy ok mode=" + mode);

            // 由系统按 mix 的 registration 建 AudioRecord，不手拼 addr= tag。
            Method createSink = findMethod(policyCls, "createAudioRecordSink", mixCls);
            if (createSink == null) {
                unregisterAudioPolicy();
                return SetupResult.fail("create_sink_unavailable", "");
            }
            Object sink = createSink.invoke(policy, audioMix);
            if (!(sink instanceof AudioRecord)) {
                unregisterAudioPolicy();
                return SetupResult.fail("create_sink_null", String.valueOf(sink));
            }
            SetupResult started = verifyAndStart((AudioRecord) sink, false);
            if (!started.ok) unregisterAudioPolicy();
            return started;
        } catch (Throwable t) {
            Log.e(TAG, "setupPolicyCapture failed", t);
            unregisterAudioPolicy();
            return SetupResult.fail("policy_setup_failed", describe(t));
        }
    }

    /** 整机输出捕获（REMOTE_SUBMIX）：覆盖最全，但设备本机静音。 */
    private SetupResult setupOutputCapture() {
        String missing = missingPermission(PERM_CAPTURE_AUDIO_OUTPUT);
        if (missing != null) {
            log("shell missing permission: " + missing);
            return SetupResult.fail("no_permission", missing);
        }
        try {
            int minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_STEREO,
                    AudioFormat.ENCODING_PCM_16BIT);
            int buf = minBuf > 0 ? minBuf * 4 : 65536;
            AudioFormat fmt = new AudioFormat.Builder()
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .setSampleRate(SR)
                    .setChannelMask(AudioFormat.CHANNEL_IN_STEREO)
                    .build();
            AudioRecord.Builder arb = new AudioRecord.Builder()
                    .setAudioSource(REMOTE_SUBMIX)
                    .setAudioFormat(fmt)
                    .setBufferSizeInBytes(buf);
            if (Build.VERSION.SDK_INT >= 31) {
                // Android 12+ 权限检查按 context 归属，给 Builder 设置 shell context。
                try {
                    AudioRecord.Builder.class.getMethod("setContext", Context.class).invoke(arb, context);
                } catch (Throwable t) {
                    log("AudioRecord.Builder.setContext not available: " + describe(t));
                }
            }
            AudioRecord record = arb.build();
            return verifyAndStart(record, Build.VERSION.SDK_INT == 30);
        } catch (Throwable t) {
            Log.e(TAG, "setupOutputCapture failed", t);
            return SetupResult.fail("output_setup_failed", describe(t));
        }
    }

    /** 校验初始化并真正进入 RECORDING；任何一步失败都释放并返回失败，绝不假报成功。 */
    private SetupResult verifyAndStart(AudioRecord record, boolean android11Workaround) {
        if (record.getState() != AudioRecord.STATE_INITIALIZED) {
            int state = record.getState();
            try { record.release(); } catch (Throwable ignored) {}
            log("AudioRecord not initialized state=" + state + " mode=" + mode);
            return SetupResult.fail("record_not_initialized", "state=" + state);
        }
        boolean started = false;
        if (android11Workaround) {
            started = startWithAndroid11Workaround(record);
        } else {
            try {
                record.startRecording();
                started = record.getRecordingState() == AudioRecord.RECORDSTATE_RECORDING;
            } catch (Throwable t) {
                log("startRecording failed: " + describe(t));
            }
        }
        if (!started) {
            int state = record.getRecordingState();
            try { record.release(); } catch (Throwable ignored) {}
            log("AudioRecord failed to start state=" + state + " mode=" + mode);
            return SetupResult.fail("record_start_failed",
                    "state=" + state + (android11Workaround ? " (Android 11 需解锁屏幕后重试)" : ""));
        }
        rec = record;
        log("AudioRecord started mode=" + mode);
        return SetupResult.ok();
    }

    /**
     * Android 11 要求录音 App 处于前台：短暂拉起 shell 的 HeapDumpActivity 伪装前台，
     * 重试 startRecording，之后 force-stop shell 包关掉伪弹窗（引擎是 app_process，不受影响）。
     * 屏幕锁定时此 workaround 无效。
     */
    private boolean startWithAndroid11Workaround(AudioRecord record) {
        try {
            Intent intent = new Intent();
            intent.setClassName("com.android.shell", "com.android.shell.HeapDumpActivity");
            intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            context.startActivity(intent);
        } catch (Throwable t) {
            log("HeapDumpActivity launch failed: " + describe(t));
        }
        boolean started = false;
        try {
            for (int i = 0; i < 5 && !started; i++) {
                try {
                    record.startRecording();
                } catch (Throwable t) {
                    log("startRecording attempt " + i + " failed: " + describe(t));
                }
                started = record.getRecordingState() == AudioRecord.RECORDSTATE_RECORDING;
                if (!started) {
                    try { Thread.sleep(100); } catch (InterruptedException e) {
                        Thread.currentThread().interrupt();
                        break;
                    }
                }
            }
        } finally {
            try {
                ActivityManager am = (ActivityManager) context.getSystemService(Context.ACTIVITY_SERVICE);
                if (am != null) {
                    ActivityManager.class.getMethod("forceStopPackage", String.class)
                            .invoke(am, "com.android.shell");
                }
            } catch (Throwable t) {
                log("forceStopPackage(com.android.shell) failed: " + describe(t));
            }
        }
        return started;
    }

    private int[] usages(boolean expanded) {
        if (expanded) {
            return new int[]{
                    AudioAttributes.USAGE_MEDIA,
                    AudioAttributes.USAGE_GAME,
                    AudioAttributes.USAGE_UNKNOWN,
                    AudioAttributes.USAGE_ALARM,
                    AudioAttributes.USAGE_NOTIFICATION,
                    AudioAttributes.USAGE_NOTIFICATION_RINGTONE,
                    AudioAttributes.USAGE_NOTIFICATION_EVENT,
                    AudioAttributes.USAGE_ASSISTANCE_ACCESSIBILITY,
                    AudioAttributes.USAGE_ASSISTANCE_NAVIGATION_GUIDANCE,
                    AudioAttributes.USAGE_ASSISTANCE_SONIFICATION,
                    AudioAttributes.USAGE_ASSISTANT,
                    AudioAttributes.USAGE_VOICE_COMMUNICATION,
                    AudioAttributes.USAGE_VOICE_COMMUNICATION_SIGNALLING,
            };
        }
        // legacy：只用 Android 6 时就存在的 usage；ASSISTANT 是 API 26 才加的，按版本决定。
        if (Build.VERSION.SDK_INT >= 26) {
            return new int[]{
                    AudioAttributes.USAGE_MEDIA,
                    AudioAttributes.USAGE_GAME,
                    AudioAttributes.USAGE_UNKNOWN,
                    AudioAttributes.USAGE_ALARM,
                    AudioAttributes.USAGE_NOTIFICATION,
                    AudioAttributes.USAGE_NOTIFICATION_RINGTONE,
                    AudioAttributes.USAGE_NOTIFICATION_EVENT,
                    AudioAttributes.USAGE_ASSISTANCE_ACCESSIBILITY,
                    AudioAttributes.USAGE_ASSISTANCE_NAVIGATION_GUIDANCE,
                    AudioAttributes.USAGE_ASSISTANCE_SONIFICATION,
                    AudioAttributes.USAGE_ASSISTANT,
            };
        }
        return new int[]{
                AudioAttributes.USAGE_MEDIA,
                AudioAttributes.USAGE_GAME,
                AudioAttributes.USAGE_UNKNOWN,
                AudioAttributes.USAGE_ALARM,
                AudioAttributes.USAGE_NOTIFICATION,
                AudioAttributes.USAGE_NOTIFICATION_RINGTONE,
                AudioAttributes.USAGE_NOTIFICATION_EVENT,
                AudioAttributes.USAGE_ASSISTANCE_ACCESSIBILITY,
                AudioAttributes.USAGE_ASSISTANCE_NAVIGATION_GUIDANCE,
                AudioAttributes.USAGE_ASSISTANCE_SONIFICATION,
        };
    }

    private String missingPermission(String... permissions) {
        for (String permission : permissions) {
            int result = context.checkPermission(permission, Process.myPid(), Process.myUid());
            if (result != PackageManager.PERMISSION_GRANTED) return permission;
        }
        return null;
    }

    private Object registerAudioPolicy(Class<?> policyCls, Object policy) throws Exception {
        Method staticRegister = findMethod(AudioManager.class, "registerAudioPolicyStatic", policyCls);
        if (staticRegister != null) {
            return staticRegister.invoke(null, policy);
        }
        return AudioManager.class.getMethod("registerAudioPolicy", policyCls).invoke(audioManager, policy);
    }

    private void unregisterAudioPolicy() {
        if (audioPolicy == null) return;
        Object policy = audioPolicy;
        audioPolicy = null;
        try {
            Class<?> policyCls = Class.forName("android.media.audiopolicy.AudioPolicy");
            Method staticUnregister = findMethod(AudioManager.class, "unregisterAudioPolicyStatic", policyCls);
            if (staticUnregister != null) {
                staticUnregister.invoke(null, policy);
            } else if (audioManager != null) {
                AudioManager.class.getMethod("unregisterAudioPolicy", policyCls).invoke(audioManager, policy);
            }
        } catch (Throwable ignored) {
        }
    }

    private void readLoop() {
        byte[] stereo = new byte[4096]; // 1024 帧 ≈ 21ms @48kHz
        byte[] mono = new byte[stereo.length / 2];
        long peakWindowStart = System.currentTimeMillis();
        int peak = 0;
        boolean nonzeroLogged = false;
        int silentSecs = 0;
        while (!closed) {
            int n;
            try {
                n = rec.read(stereo, 0, stereo.length);
            } catch (Throwable t) {
                log("read error: " + describe(t));
                break;
            }
            if (n > 0) {
                int frames = n / 4;
                for (int i = 0; i < frames; i++) {
                    int l = (stereo[i * 4] & 0xFF) | (stereo[i * 4 + 1] << 8);
                    int r = (stereo[i * 4 + 2] & 0xFF) | (stereo[i * 4 + 3] << 8);
                    int m = (l + r) / 2;
                    int a = Math.abs(m);
                    if (a > peak) peak = a;
                    mono[i * 2] = (byte) (m & 0xFF);
                    mono[i * 2 + 1] = (byte) ((m >> 8) & 0xFF);
                }
                byte[] frame = new byte[frames * 2];
                System.arraycopy(mono, 0, frame, 0, frame.length);
                send(TYPE_FRAME, 0, frame);
                long now = System.currentTimeMillis();
                if (now - peakWindowStart >= 1000) {
                    // 峰值诊断：引擎就绪/started 只证明在读，peak 才证明
                    // 路由真把声音送进回环（虚拟屏全零排障靠它分层）
                    if (peak > 0 && !nonzeroLogged) {
                        nonzeroLogged = true;
                        log("capture peak=" + peak + " mode=" + mode);
                    }
                    if (peak == 0) {
                        silentSecs++;
                        if (silentSecs == 5) log("capture silent 5s peak=0 mode=" + mode);
                    } else {
                        silentSecs = 0;
                    }
                    peak = 0;
                    peakWindowStart = now;
                }
            } else if (n < 0) {
                log("read returned error code=" + n);
                break;
            }
        }
        shutdown();
    }

    /** 阻塞等待 App 发 'Q' 或断开连接。 */
    private void waitClose() {
        try {
            int b;
            while (!closed && (b = in.read()) >= 0) {
                if (b == 'Q') break;
            }
        } catch (Throwable ignored) {
        } finally {
            shutdown();
        }
    }

    private void send(int type, int flags, byte[] payload) {
        synchronized (this) {
            sendLocked(type, flags, payload);
        }
    }

    private void sendLocked(int type, int flags, byte[] payload) {
        if (closed || payload == null) return;
        try {
            out.writeByte(type);
            out.writeByte(flags);
            out.writeInt(payload.length);
            out.write(payload);
            out.flush();
        } catch (Throwable t) {
            // 写失败说明客户端已断开；只标记关闭，资源释放交给 shutdown（避免持锁递归）。
            closed = true;
            try { socket.close(); } catch (Throwable ignored) {}
        }
    }

    private void log(String msg) {
        Log.i(TAG, msg);
        // 客户端把引擎 stdout 重定向到应用专属缓存的 bbcast_audio.log，失败时读回排障。
        System.out.println("[AudioEngine] " + msg);
        System.out.flush();
        synchronized (this) {
            if (!helloSent) {
                pendingLogs.add(msg);
            } else {
                sendLocked(TYPE_LOG, 0, msg.getBytes(StandardCharsets.UTF_8));
            }
        }
    }

    private void shutdown() {
        synchronized (this) {
            if (closed && rec == null && audioPolicy == null) return;
            closed = true;
        }
        try {
            if (rec != null && rec.getRecordingState() == AudioRecord.RECORDSTATE_RECORDING) rec.stop();
        } catch (Throwable ignored) {}
        try { if (rec != null) rec.release(); } catch (Throwable ignored) {}
        rec = null;
        unregisterAudioPolicy();
        try { socket.close(); } catch (Throwable ignored) {}
    }

    private static Method findMethod(Class<?> cls, String name, Class<?>... params) {
        try {
            return cls.getMethod(name, params);
        } catch (NoSuchMethodException e) {
            try {
                Method m = cls.getDeclaredMethod(name, params);
                m.setAccessible(true);
                return m;
            } catch (Throwable ignored) {
                return null;
            }
        }
    }

    private static int staticIntField(Class<?> cls, String name, int fallback) {
        try {
            return cls.getField(name).getInt(null);
        } catch (Throwable ignored) {
            return fallback;
        }
    }

    private static String describe(Throwable t) {
        Throwable cause = t instanceof InvocationTargetException && t.getCause() != null
                ? t.getCause() : t;
        String msg = cause.getMessage();
        return cause.getClass().getSimpleName() + (msg == null || msg.isEmpty() ? "" : ": " + msg);
    }
}
