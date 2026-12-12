// SPDX-FileCopyrightText: 2026 BB Cast contributors
// SPDX-License-Identifier: Apache-2.0
//
// Shell 身份音频引擎（B 方案）。
// 以 app_process + Android shell(uid 2000) 运行，用 AudioPolicy/AudioMix 注册一路“回环 mix”
// （ROUTE_FLAG_LOOP_BACK|ROUTE_FLAG_RENDER：既回环给本引擎、又保留扬声器外放），
// 再用 AudioRecord(REMOTE_SUBMIX) 把系统内其它 App 播放的声音读出来，通过本机 TCP 回传给 App 进程。
//
// 依赖 shell 持有 CAPTURE_AUDIO_OUTPUT / MODIFY_AUDIO_ROUTING（电视盒子/多数 AOSP TV 有；
// 普通零售手机不一定）。相关隐藏 API 全部走反射，避免与特定 SDK 强绑。
//
// 协议（本机 TCP，单客户端，与 VirtualEngine 一致）：
//   app -> engine: byte 0 + UTF token，随后可发一个字节 'Q' 表示退出
//   engine -> app: [type:byte][flags:byte][len:int][payload]
//     type 9 = hello JSON {"sampleRate":48000,"channels":2,"encoding":"pcm16"}
//     type 1 = PCM16LE 帧（flags 保留）
//     type 8 = 日志文本
package com.bbcast.tv.virtual;

import android.content.Context;
import android.media.AudioFormat;
import android.media.AudioRecord;
import android.media.AudioAttributes;
import android.media.MediaRecorder;
import android.os.Build;
import android.os.Looper;
import android.os.Process;
import android.util.Log;

import org.json.JSONObject;

import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.lang.reflect.Method;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;

public final class AudioEngine {
    private static final String TAG = "BBAudioEngine";
    private static final int TYPE_FRAME = 1;
    private static final int TYPE_LOG = 8;
    private static final int TYPE_HELLO = 9;

    private static final int SR = 48000;
    private static final int CHANNELS = 2;
    private static final int REMOTE_SUBMIX = 8; // MediaRecorder.AudioSource.REMOTE_SUBMIX
    private static final int RULE_MATCH_ATTRIBUTE_USAGE = 0x0001;
    private static final int ROUTE_FLAG_RENDER = 0x1;
    private static final int ROUTE_FLAG_LOOP_BACK = 0x2;

    private final Context context;
    private final Socket socket;
    private final DataOutputStream out;
    private final DataInputStream in;
    private volatile boolean closed = false;
    private AudioRecord rec;
    private Object audioPolicy; // android.media.audiopolicy.AudioPolicy
    private Object audioManager;

    public static void main(String[] args) {
        try {
            if (Process.myUid() != 2000) throw new SecurityException("shell identity required");
            if (args.length < 2) throw new IllegalArgumentException("usage: port token");
            int port = Integer.parseInt(args[0]);
            String token = args[1];
            if (port < 1024 || port > 65535) throw new IllegalArgumentException("invalid port");

            Looper.prepareMainLooper();
            Context context = ShellContext.create();

            ServerSocket server = new ServerSocket();
            server.setReuseAddress(true);
            server.bind(new InetSocketAddress(InetAddress.getByName("127.0.0.1"), port), 1);
            server.setSoTimeout(20000);
            Socket s = server.accept();
            s.setTcpNoDelay(true);
            DataInputStream in = new DataInputStream(s.getInputStream());
            DataOutputStream out = new DataOutputStream(s.getOutputStream());
            int hello = in.readUnsignedByte();
            if (hello != 0 || !token.equals(in.readUTF())) throw new SecurityException("bad client token");

            AudioEngine engine = new AudioEngine(context, s, in, out);
            engine.start();
            engine.waitClose();
        } catch (Throwable t) {
            Log.e(TAG, "engine stopped", t);
            System.exit(1);
        }
    }

    private AudioEngine(Context context, Socket socket, DataInputStream in, DataOutputStream out) {
        this.context = context;
        this.socket = socket;
        this.in = in;
        this.out = out;
    }

    private void start() throws Exception {
        setupAudio();
        JSONObject hello = new JSONObject()
                .put("sampleRate", SR).put("channels", CHANNELS).put("encoding", "pcm16");
        send(TYPE_HELLO, 0, hello.toString().getBytes(StandardCharsets.UTF_8));
        log("audio engine ready sr=" + SR + " ch=" + CHANNELS);
        Thread reader = new Thread(this::readLoop, "bb-audio-read");
        reader.setDaemon(true);
        reader.start();
    }

    private void setupAudio() {
        try {
            audioManager = context.getSystemService(Context.AUDIO_SERVICE);
            String registration = registerLoopbackMix();
            AudioFormat fmt = new AudioFormat.Builder()
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .setSampleRate(SR)
                    .setChannelMask(AudioFormat.CHANNEL_IN_STEREO)
                    .build();
            int minBuf = AudioRecord.getMinBufferSize(SR, AudioFormat.CHANNEL_IN_STEREO, AudioFormat.ENCODING_PCM_16BIT);
            int buf = minBuf > 0 ? minBuf * 4 : 65536;

            AudioAttributes.Builder aab = new AudioAttributes.Builder();
            try {
                Method m = AudioAttributes.Builder.class.getMethod("setInternalCapturePreset", int.class);
                m.invoke(aab, REMOTE_SUBMIX);
            } catch (Throwable t) {
                log("setInternalCapturePreset not available: " + t);
            }
            if (registration != null && !registration.isEmpty()) {
                // addTag 是 @hide（公开 SDK 不可见），走反射
                try {
                    Method addTag = AudioAttributes.Builder.class.getMethod("addTag", String.class);
                    addTag.invoke(aab, "addr=" + registration);
                } catch (Throwable t) {
                    log("addTag not available: " + t);
                }
            }
            AudioAttributes capAttrs = aab.build();

            AudioRecord.Builder arb = new AudioRecord.Builder()
                    .setAudioFormat(fmt)
                    .setBufferSizeInBytes(buf);
            // setAudioAttributes 是 @hide，走反射；不可用时回退 setAudioSource(REMOTE_SUBMIX)
            boolean attrsSet = false;
            try {
                Method setAttrs = AudioRecord.Builder.class.getMethod("setAudioAttributes", AudioAttributes.class);
                setAttrs.invoke(arb, capAttrs);
                attrsSet = true;
            } catch (Throwable t) {
                log("setAudioAttributes not available: " + t);
            }
            if (!attrsSet) {
                try { arb.setAudioSource(REMOTE_SUBMIX); } catch (Throwable t) { log("setAudioSource(REMOTE_SUBMIX) failed: " + t); }
            }
            rec = arb.build();
            if (rec.getState() != AudioRecord.STATE_INITIALIZED) {
                log("AudioRecord not initialized (state=" + rec.getState() + ")");
                try { rec.release(); } catch (Throwable ignored) {}
                rec = null;
                return;
            }
            rec.startRecording();
            if (rec.getRecordingState() != AudioRecord.RECORDSTATE_RECORDING) {
                log("AudioRecord failed to start (state=" + rec.getRecordingState() + ")");
            } else {
                log("AudioRecord started (REMOTE_SUBMIX)");
            }
        } catch (Throwable t) {
            Log.e(TAG, "setupAudio failed", t);
            log("setupAudio failed: " + t);
        }
    }

    /** 反射注册 AudioPolicy 回环 mix，返回 registration 字符串（部分版本返回 int，则返回 null）。 */
    private String registerLoopbackMix() {
        try {
            Class<?> amrCls = Class.forName("android.media.audiopolicy.AudioMixingRule");
            Class<?> amrBCls = Class.forName("android.media.audiopolicy.AudioMixingRule$Builder");
            Object amrB = amrBCls.getConstructor().newInstance();
            Method addRule = amrBCls.getMethod("addRule", AudioAttributes.class, int.class);
            int[] usages = new int[]{
                    AudioAttributes.USAGE_MEDIA, AudioAttributes.USAGE_GAME, AudioAttributes.USAGE_UNKNOWN
            };
            for (int usage : usages) {
                AudioAttributes aa = new AudioAttributes.Builder().setUsage(usage).build();
                addRule.invoke(amrB, aa, RULE_MATCH_ATTRIBUTE_USAGE);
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
            mixBCls.getMethod("setRouteFlags", int.class).invoke(mixB, ROUTE_FLAG_LOOP_BACK | ROUTE_FLAG_RENDER);
            Object audioMix = mixBCls.getMethod("build").invoke(mixB);

            Class<?> policyCls = Class.forName("android.media.audiopolicy.AudioPolicy");
            Class<?> policyBCls = Class.forName("android.media.audiopolicy.AudioPolicy$Builder");
            Object policyB = policyBCls.getConstructor(Context.class).newInstance(context);
            policyBCls.getMethod("addMix", mixCls).invoke(policyB, audioMix);
            Object policy = policyBCls.getMethod("build").invoke(policyB);
            audioPolicy = policy;

            Method register = audioManager.getClass().getMethod("registerAudioPolicy", policyCls);
            Object res = register.invoke(audioManager, policy);
            if (res instanceof String) {
                log("registerAudioPolicy ok, registration=" + res);
                return (String) res;
            }
            // 旧版本返回 int 状态码；0 = SUCCESS
            if (res instanceof Integer) {
                log("registerAudioPolicy(int)=" + res);
                if ((Integer) res == 0) {
                    // 尝试取 registration（部分版本 AudioPolicy 有 getRegistration）
                    try {
                        Method getReg = policyCls.getMethod("getRegistration");
                        Object r = getReg.invoke(policy);
                        if (r instanceof String) return (String) r;
                    } catch (Throwable ignored) {}
                }
            }
            return null;
        } catch (Throwable t) {
            Log.e(TAG, "registerLoopbackMix failed", t);
            log("registerMix failed: " + t);
            return null;
        }
    }

    private void readLoop() {
        if (rec == null) {
            log("no AudioRecord, cannot capture");
            return;
        }
        byte[] buf = new byte[4096];
        while (!closed) {
            int n;
            try {
                n = rec.read(buf, 0, buf.length);
            } catch (Throwable t) {
                log("read error: " + t);
                break;
            }
            if (n > 0) {
                byte[] frame = new byte[n];
                System.arraycopy(buf, 0, frame, 0, n);
                send(TYPE_FRAME, 0, frame);
            } else if (n < 0) {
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

    private synchronized void send(int type, int flags, byte[] payload) {
        if (closed || payload == null) return;
        try {
            out.writeByte(type);
            out.writeByte(flags);
            out.writeInt(payload.length);
            out.write(payload);
            out.flush();
        } catch (Throwable t) {
            shutdown();
        }
    }

    private void log(String msg) {
        Log.i(TAG, msg);
        try { send(TYPE_LOG, 0, msg.getBytes(StandardCharsets.UTF_8)); } catch (Throwable ignored) {}
    }

    private void shutdown() {
        if (closed) return;
        closed = true;
        try { if (rec != null && rec.getRecordingState() == AudioRecord.RECORDSTATE_RECORDING) rec.stop(); } catch (Throwable ignored) {}
        try { if (rec != null) rec.release(); } catch (Throwable ignored) {}
        try {
            if (audioManager != null && audioPolicy != null) {
                Class<?> policyCls = Class.forName("android.media.audiopolicy.AudioPolicy");
                audioManager.getClass().getMethod("unregisterAudioPolicy", policyCls).invoke(audioManager, audioPolicy);
            }
        } catch (Throwable ignored) {}
        try { socket.close(); } catch (Throwable ignored) {}
    }
}
