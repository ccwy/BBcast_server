// SPDX-FileCopyrightText: 2026 BB Cast contributors
// SPDX-License-Identifier: Apache-2.0
//
// Shell 身份音频引擎。以 app_process + Android shell(uid 2000) 运行，只做整机输出内录：
//
//   output-mute（Android 11+）：AudioRecord(REMOTE_SUBMIX) 抓整机输出，覆盖面最全，
//     声音被重定向、设备本机静音（屏蔽外放）。Android 11 需前台 workaround，
//     12+ 给 Builder 设置 shell context。
//   output-speaker（Android 11+）：同整机输出，引擎把捕获的立体声 PCM 回放扬声器，
//     不屏蔽外放。回放走 USAGE_ALARM + 指定扬声器设备，避免回放流再被重定向进
//     REMOTE_SUBMIX 形成回声环；回放建不起来/被路由进 submix 时明确失败，不假装不屏蔽。
//   普通 AudioPolicy 回环复制（playback/playback-mute）已去除：源应用 opt-out 时
//     启动成功却全零，只剩整机输出两档。
//
// 协议（本机 TCP，单客户端，与 VirtualEngine 一致）：
//   app -> engine: byte 0 + UTF token，随后可发一个字节 'Q' 表示退出
//   engine -> app: [type:byte][flags:byte][len:int][payload]
//     type 9 = hello JSON {"ok":bool,"mode":"output-speaker|output-mute","reason":"...",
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
import android.media.AudioDeviceInfo;
import android.media.AudioRecord;
import android.media.AudioTrack;
import android.os.Build;
import android.os.Looper;
import android.os.Process;
import android.util.Log;

import org.json.JSONObject;

import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.lang.reflect.InvocationTargetException;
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

    private final Context context;
    private final Socket socket;
    private final DataOutputStream out;
    private final DataInputStream in;
    private final String mode;
    private volatile boolean closed = false;
    private boolean helloSent = false;
    private final List<String> pendingLogs = new ArrayList<>();
    private AudioRecord rec;
    private AudioTrack speakerTrack; // output-speaker 回放扬声器，output-mute 为 null
    private boolean speakerWriteFailedLogged = false;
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
            if (!"output-speaker".equals(mode) && !"output-mute".equals(mode)) {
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
        return "output-speaker";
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
            if (sdk < 30) return SetupResult.fail("output_requires_android11", "sdk=" + sdk);
            return setupOutputCapture();
        } catch (Throwable t) {
            Log.e(TAG, "setupAudio failed", t);
            return SetupResult.fail("setup_failed", describe(t));
        }
    }

    /** 整机输出捕获（REMOTE_SUBMIX）：覆盖最全；output-mute 本机静音，output-speaker 回放扬声器。 */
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
            SetupResult started = verifyAndStart(record, Build.VERSION.SDK_INT == 30);
            if (!started.ok) return started;
            if ("output-speaker".equals(mode)) {
                SetupResult speaker = setupSpeakerPlayback();
                if (!speaker.ok) {
                    // 不屏蔽档回放不起来就明确失败，不静默变成屏蔽外放。
                    try { rec.stop(); } catch (Throwable ignored) {}
                    try { rec.release(); } catch (Throwable ignored) {}
                    rec = null;
                    return speaker;
                }
            }
            return started;
        } catch (Throwable t) {
            Log.e(TAG, "setupOutputCapture failed", t);
            return SetupResult.fail("output_setup_failed", describe(t));
        }
    }


    /**
     * 不屏蔽外放回放：整机输出重定向后扬声器无声，把捕获 PCM 回放扬声器。
     * 回放流用 USAGE_ALARM 并指定内置扬声器，避免再被重定向进 REMOTE_SUBMIX
     * 形成回声环；路由真进了 submix 就失败，不假装不屏蔽。
     */
    private SetupResult setupSpeakerPlayback() {
        try {
            int minBuf = AudioTrack.getMinBufferSize(SR, AudioFormat.CHANNEL_OUT_STEREO,
                    AudioFormat.ENCODING_PCM_16BIT);
            int buf = minBuf > 0 ? minBuf * 4 : 65536;
            AudioTrack track = new AudioTrack.Builder()
                    .setAudioAttributes(new AudioAttributes.Builder()
                            .setUsage(AudioAttributes.USAGE_ALARM)
                            .setContentType(AudioAttributes.CONTENT_TYPE_MUSIC)
                            .build())
                    .setAudioFormat(new AudioFormat.Builder()
                            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                            .setSampleRate(SR)
                            .setChannelMask(AudioFormat.CHANNEL_OUT_STEREO)
                            .build())
                    .setBufferSizeInBytes(buf)
                    .setTransferMode(AudioTrack.MODE_STREAM)
                    .build();
            if (track.getState() != AudioTrack.STATE_INITIALIZED) {
                try { track.release(); } catch (Throwable ignored) {}
                return SetupResult.fail("speaker_playback_failed", "state=" + track.getState());
            }
            if (audioManager != null) {
                for (AudioDeviceInfo d : audioManager.getDevices(AudioManager.GET_DEVICES_OUTPUTS)) {
                    if (d.getType() == AudioDeviceInfo.TYPE_BUILTIN_SPEAKER) {
                        track.setPreferredDevice(d);
                        break;
                    }
                }
            }
            track.setVolume(1.0f);
            track.play();
            if (track.getPlayState() != AudioTrack.PLAYSTATE_PLAYING) {
                try { track.release(); } catch (Throwable ignored) {}
                return SetupResult.fail("speaker_playback_failed", "playState=" + track.getPlayState());
            }
            // 先喂一帧静音触发路由，再核对没被重定向进 REMOTE_SUBMIX。
            track.write(new byte[4096], 0, 4096, AudioTrack.WRITE_NON_BLOCKING);
            AudioDeviceInfo routed = track.getRoutedDevice();
            int routedType = routed != null ? routed.getType() : -1;
            int alarmVol = audioManager != null
                    ? audioManager.getStreamVolume(AudioManager.STREAM_ALARM) : -1;
            int alarmMax = audioManager != null
                    ? audioManager.getStreamMaxVolume(AudioManager.STREAM_ALARM) : -1;
            log("speaker playback ready routedType=" + routedType
                    + " alarmVolume=" + alarmVol + "/" + alarmMax);
            if (routedType == AudioDeviceInfo.TYPE_REMOTE_SUBMIX) {
                try { track.stop(); } catch (Throwable ignored) {}
                try { track.release(); } catch (Throwable ignored) {}
                return SetupResult.fail("speaker_playback_failed", "routed to remote submix");
            }
            speakerTrack = track;
            return SetupResult.ok();
        } catch (Throwable t) {
            Log.e(TAG, "setupSpeakerPlayback failed", t);
            return SetupResult.fail("speaker_playback_failed", describe(t));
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

    private String missingPermission(String... permissions) {
        for (String permission : permissions) {
            int result = context.checkPermission(permission, Process.myPid(), Process.myUid());
            if (result != PackageManager.PERMISSION_GRANTED) return permission;
        }
        return null;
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
                if (speakerTrack != null) {
                    // 非阻塞回放：扬声器缓冲满就丢这一帧，绝不拖住采集/发送。
                    int w = speakerTrack.write(stereo, 0, frames * 4, AudioTrack.WRITE_NON_BLOCKING);
                    if (w < 0 && !speakerWriteFailedLogged) {
                        speakerWriteFailedLogged = true;
                        log("speaker playback write failed code=" + w);
                    }
                }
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
            if (closed && rec == null && speakerTrack == null) return;
            closed = true;
        }
        try {
            if (rec != null && rec.getRecordingState() == AudioRecord.RECORDSTATE_RECORDING) rec.stop();
        } catch (Throwable ignored) {}
        try { if (rec != null) rec.release(); } catch (Throwable ignored) {}
        rec = null;
        try { if (speakerTrack != null) speakerTrack.stop(); } catch (Throwable ignored) {}
        try { if (speakerTrack != null) speakerTrack.release(); } catch (Throwable ignored) {}
        speakerTrack = null;
        try { socket.close(); } catch (Throwable ignored) {}
    }

    private static String describe(Throwable t) {
        Throwable cause = t instanceof InvocationTargetException && t.getCause() != null
                ? t.getCause() : t;
        String msg = cause.getMessage();
        return cause.getClass().getSimpleName() + (msg == null || msg.isEmpty() ? "" : ": " + msg);
    }
}
