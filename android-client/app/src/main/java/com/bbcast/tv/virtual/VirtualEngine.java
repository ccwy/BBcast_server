// SPDX-FileCopyrightText: 2026 BB Cast contributors
// SPDX-License-Identifier: Apache-2.0
//
// Virtual-screen engine. This class is started with app_process as the Android shell user
// (uid 2000), creates an isolated VirtualDisplay and encodes it to H.264 for the app process.
// The display/encoder design follows DD-Remote's VirtualDisplayController and H264Encoder
// (Copyright 2026 ybblab, Apache-2.0); see assets/licenses/ddremote.

package com.bbcast.tv.virtual;

import android.content.Context;
import android.content.pm.PackageInfo;
import android.hardware.display.DisplayManager;
import android.hardware.display.VirtualDisplay;
import android.media.MediaCodecInfo;
import android.os.Build;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.Looper;
import android.os.Process;
import android.os.SystemClock;
import android.util.Log;
import android.view.Display;

import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.File;
import java.io.InputStreamReader;
import java.lang.reflect.Method;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Minimal shell-side virtual display.
 *
 * Protocol (localhost TCP, one app client):
 *   app -> engine: byte 0 + UTF token, then UTF-8 command lines
 *   engine -> app: [type:byte][flags:byte][len:int][payload]
 *     type 9 = hello JSON, 3 = codec config JSON, 1 = H.264 Annex-B frame, 8 = log text
 */
public final class VirtualEngine {
    private static final String TAG = "BBVirtualEngine";
    private static final int TYPE_FRAME = 1;
    private static final int TYPE_CONFIG = 3;
    private static final int TYPE_LOG = 8;
    private static final int TYPE_HELLO = 9;
    private static final int TYPE_ACK = 10;
    private static final long WAKE_LOCK_TIMEOUT_MS = 10 * 60 * 1000L;
    private static final int SCREEN_BRIGHT_WAKE_LOCK = 0x0000000a;
    private static final int ACQUIRE_CAUSES_WAKEUP = 0x10000000;
    private static final int WAKE_REASON_APPLICATION = 2;

    private final Context context;
    private final int width;
    private final int height;
    private final int density;
    private final String token;
    private final String packageName;
    private final int fps;
    private final DataOutputStream out;
    private final BufferedReader commands;
    private final Socket socket;
    private final HandlerThread displayThread;
    private final Handler displayHandler;
    private final AtomicBoolean closed = new AtomicBoolean(false);
    private final ScheduledExecutorService keepAlive = Executors.newSingleThreadScheduledExecutor(r -> {
        Thread t = new Thread(r, "bb-virtual-keepalive");
        t.setDaemon(true);
        return t;
    });

    private volatile VirtualDisplay display;
    private volatile boolean displayPaused;
    private volatile boolean helloSent;
    private String pendingConfig;
    private volatile int displayId = -1;
    private volatile H264Encoder encoder;
    // 催帧无 IDR 升级：编码器忽略 requestSyncFrame 时重绑 surface 强制重绘 IDR
    private volatile long keyRequestAtMs = 0;
    private volatile long lastKeyFrameAtMs = 0;
    private volatile long lastSurfaceRebindAtMs = 0;
    private volatile int encWidth = 0;
    private volatile int encHeight = 0;
    private volatile int encDensity = 0;
    private Object wakeLock;
    private volatile long lastInteractiveAt;

    public static void main(String[] args) {
        try {
            if (Process.myUid() != 2000 || args.length < 8) {
                throw new SecurityException("shell identity and 8 arguments required");
            }
            int appUid = Integer.parseInt(args[0]);
            int width = Integer.parseInt(args[1]);
            int height = Integer.parseInt(args[2]);
            int density = Integer.parseInt(args[3]);
            String token = args[4];
            String pkg = args[5];
            int fps = Integer.parseInt(args[6]);
            int port = Integer.parseInt(args[7]);
            if (port < 1024 || port > 65535) throw new IllegalArgumentException("invalid port");

            Looper.prepareMainLooper();
            Context context = ShellContext.create();
            verifyApp(context, pkg, appUid);

            ServerSocket server = new ServerSocket();
            server.setReuseAddress(true);
            server.bind(new InetSocketAddress(InetAddress.getByName("127.0.0.1"), port), 1);
            server.setSoTimeout(20_000);
            Socket socket = server.accept();
            socket.setTcpNoDelay(true);
            DataInputStream in = new DataInputStream(socket.getInputStream());
            DataOutputStream out = new DataOutputStream(socket.getOutputStream());
            int helloType = in.readUnsignedByte();
            if (helloType != 0 || !token.equals(in.readUTF())) {
                throw new SecurityException("bad client token");
            }
            BufferedReader commands = new BufferedReader(new InputStreamReader(socket.getInputStream(), StandardCharsets.UTF_8));
            VirtualEngine engine = new VirtualEngine(context, width, height, density, token, pkg, fps, socket, in, out, commands);
            engine.start();
            Thread commandThread = new Thread(engine::commandLoop, "bb-virtual-commands");
            commandThread.setDaemon(true);
            commandThread.start();
            Looper.loop();
        } catch (Throwable t) {
            Log.e(TAG, "engine stopped", t);
            // 诊断日志文件只收 stdout/stderr，异常只进 logcat 会让客户端
            // 读到空日志无从定位（小米安卓14启动失败实测）
            System.err.println("virtual engine stopped: " + t);
            t.printStackTrace();
            System.exit(1);
        }
    }

    private static void verifyApp(Context context, String pkg, int appUid) throws Exception {
        PackageInfo info = context.getPackageManager().getPackageInfo(pkg, 0);
        if (info.applicationInfo == null || info.applicationInfo.uid != appUid) {
            throw new SecurityException("app uid mismatch");
        }
        String classPath = System.getProperty("java.class.path", "");
        String source = info.applicationInfo.sourceDir;
        if (source == null || !classPath.contains(source)) {
            throw new SecurityException("classpath does not belong to " + pkg);
        }
    }

    private VirtualEngine(Context context, int width, int height, int density, String token,
                          String packageName, int fps, Socket socket, DataInputStream in,
                          DataOutputStream out, BufferedReader commands) {
        this.context = context;
        this.width = Math.max(320, width & ~1);
        this.height = Math.max(320, height & ~1);
        this.density = Math.max(120, density);
        this.token = token;
        this.packageName = packageName;
        this.fps = Math.max(5, Math.min(60, fps));
        this.socket = socket;
        this.out = out;
        this.commands = commands;
        this.displayThread = new HandlerThread("bb-virtual-display");
        this.displayThread.start();
        this.displayHandler = new Handler(displayThread.getLooper());
    }

    private void start() throws Exception {
        int[] aligned = H264Encoder.alignDimensions(width, height);
        int encW = aligned[0];
        int encH = aligned[1];
        // 编码器可能因对齐/能力上限改变尺寸；显示面必须用同一尺寸，否则画面会被二次拉伸。
        float dimScale = Math.min(encW / (float) this.width, encH / (float) this.height);
        int displayDensity = Math.max(120, Math.round(this.density * dimScale));
        int bitRate = Math.min(15_000_000, Math.max(2_000_000,
                (int) ((long) encW * encH * fps * 0.15)));
        final H264Encoder[] holder = new H264Encoder[1];
        H264Encoder h264 = new H264Encoder(encW, encH, bitRate, fps, new H264Encoder.PacketListener() {
            @Override
            public void onConfig(String codecString, int w, int h) {
                try {
                    H264Encoder self = holder[0];
                    byte[] config = self == null ? null : self.getCodecConfig();
                    String sps = config == null ? "" :
                            android.util.Base64.encodeToString(config, android.util.Base64.NO_WRAP);
                    JSONObject cfg = new JSONObject()
                            .put("codec", codecString)
                            .put("sps", sps)
                            .put("width", w)
                            .put("height", h);
                    String json = cfg.toString();
                    // hello 必须是客户端读到的第一个包；编码器可能在 createVirtualDisplay 之前
                    // 就吐出 output-format，这里先缓存，等 hello 发完再补发配置。
                    synchronized (VirtualEngine.this) {
                        if (!helloSent) {
                            pendingConfig = json;
                            return;
                        }
                    }
                    send(TYPE_CONFIG, 0, json.getBytes(StandardCharsets.UTF_8));
                } catch (Throwable t) {
                    Log.w(TAG, "send config failed", t);
                }
            }

            @Override
            public void onPacket(long ptsUs, int flags, byte[] annexB) {
                if ((flags & H264Encoder.FLAG_KEY_FRAME) != 0) lastKeyFrameAtMs = System.currentTimeMillis();
                if (!helloSent) return;
                send(TYPE_FRAME, (flags & H264Encoder.FLAG_KEY_FRAME) != 0 ? 1 : 0, annexB);
            }

            @Override
            public void onError(Throwable error) {
                log("encoder error: " + error);
            }
        });
        holder[0] = h264;
        this.encoder = h264;

        DisplayManager dm = (DisplayManager) context.getSystemService(Context.DISPLAY_SERVICE);
        if (dm == null) throw new IllegalStateException("DisplayManager unavailable");
        // 必须让虚拟屏拥有独立焦点，否则 Android 14 上所有 key/text 注入都找不到目标窗口，
        // 表现就是数字、英文、中文全部填不进去（不是 Unicode 的问题）。
        int flags = PlatformCompat.virtualDisplayFlags(Build.VERSION.SDK_INT, true);
        VirtualDisplay created = dm.createVirtualDisplay("BB Cast Virtual", encW, encH,
                displayDensity, h264.getInputSurface(), flags, new VirtualDisplay.Callback() {
                    @Override
                    public void onPaused() {
                        displayPaused = true;
                        log("virtual display paused");
                    }

                    @Override
                    public void onResumed() {
                        displayPaused = false;
                        log("virtual display resumed");
                    }
                }, displayHandler);
        if (created == null || created.getDisplay() == null) {
            throw new IllegalStateException("createVirtualDisplay returned null");
        }
        this.encWidth = encW;
        this.encHeight = encH;
        this.encDensity = displayDensity;
        this.display = created;
        this.displayId = created.getDisplay().getDisplayId();
        keepInteractive();
        keepAlive.scheduleWithFixedDelay(this::keepInteractive, 4, 4, TimeUnit.MINUTES);

        JSONObject hello = new JSONObject()
                .put("displayId", displayId)
                .put("width", encW)
                .put("height", encH)
                .put("density", displayDensity);
        send(TYPE_HELLO, 0, hello.toString().getBytes(StandardCharsets.UTF_8));
        String pending;
        synchronized (this) {
            helloSent = true;
            pending = pendingConfig;
            pendingConfig = null;
        }
        if (pending != null) {
            send(TYPE_CONFIG, 0, pending.getBytes(StandardCharsets.UTF_8));
        }
        launchHome();
        log("virtual display ready id=" + displayId + " " + encW + "x" + encH + "@" + displayDensity + "dpi");
        displayHandler.postDelayed(this::maintainDisplay, 5000);
    }

    /**
     * 虚拟屏不是真实屏幕，锁屏/系统回收后 surface 会失效；DD-Remote 同样做了周期性保活。
     * 这里只做轻量恢复：显示暂停或 surface 丢失时重新绑定编码器输入面。
     */
    private void maintainDisplay() {
        if (closed.get() || display == null) {
            return;
        }
        keepInteractive();
        try {
            Display d = display.getDisplay();
            if (d == null || !d.isValid()) {
                return;
            }
            if (displayPaused || d.getState() == Display.STATE_OFF) {
                display.setSurface(null);
                display.setSurface(encoder.getInputSurface());
                encoder.requestSyncFrame();
                log("virtual display surface rebound");
            } else if (encoder != null && lastKeyFrameAtMs > 0
                    && System.currentTimeMillis() - lastKeyFrameAtMs >= 4000
                    && System.currentTimeMillis() - lastSurfaceRebindAtMs >= 4000) {
                // 保底 IDR：超过 4 秒无关键帧主动逼帧，不只等外部催帧
                lastSurfaceRebindAtMs = System.currentTimeMillis();
                if (encWidth > 4) display.resize(encWidth - 2, encHeight, encDensity);
                display.setSurface(null);
                display.setSurface(encoder.getInputSurface());
                display.resize(encWidth, encHeight, encDensity);
                encoder.requestSyncFrame();
                log("no IDR 4s, resize jitter + surface rebound");
            }
        } catch (Throwable t) {
            Log.w(TAG, "virtual display maintain failed", t);
        } finally {
            displayHandler.postDelayed(this::maintainDisplay, 5000);
        }
    }

    private void commandLoop() {
        try {
            String line;
            while (!closed.get() && (line = commands.readLine()) != null) {
                line = line.trim();
                if (line.isEmpty()) continue;
                if (line.equals("QUIT")) break;
                if (line.startsWith("FPS ")) {
                    int f = Integer.parseInt(line.substring(4).trim());
                    H264Encoder h = encoder;
                    if (h != null) h.setFps(f);
                } else if (line.equals("KEYFRAME")) {
                    H264Encoder h = encoder;
                    if (h != null) h.requestSyncFrame();
                    long now = System.currentTimeMillis();
                    if (keyRequestAtMs == 0 || lastKeyFrameAtMs >= keyRequestAtMs) keyRequestAtMs = now;
                    if (now - keyRequestAtMs >= 2000 && lastKeyFrameAtMs < keyRequestAtMs
                            && now - lastSurfaceRebindAtMs >= 4000 && display != null && h != null) {
                        lastSurfaceRebindAtMs = now;
                        keyRequestAtMs = 0;
                        try {
                            // resize 抖动+Surface 重挂强制重绘静止画面逼输入帧，
                            // 仅重挂 Surface 不触发重绘（真机日志证实）
                            if (encWidth > 4) display.resize(encWidth - 2, encHeight, encDensity);
                            display.setSurface(null);
                            display.setSurface(h.getInputSurface());
                            display.resize(encWidth, encHeight, encDensity);
                            h.requestSyncFrame();
                            log("keyframe no IDR, resize jitter + surface rebound");
                        } catch (Throwable t) {
                            log("surface rebind failed: " + t);
                        }
                    }
                } else if (line.startsWith("LAUNCH ")) {
                    String component = line.substring(7).trim();
                    if (component.matches("[A-Za-z0-9_.$/]+")) {
                        runAm("start", "--display", String.valueOf(displayId), "-n", component);
                    }
                } else if (line.equals("HOME")) {
                    launchHome();
                } else if (line.startsWith("TEXT ")) {
                    String okText = line.substring(5).trim();
                    boolean ok = false;
                    try {
                        String text = new String(android.util.Base64.decode(okText, android.util.Base64.NO_WRAP), StandardCharsets.UTF_8);
                        ok = FocusedTextInput.insert(displayId, text);
                    } catch (Throwable t) {
                        log("text inject failed: " + t);
                    }
                    try {
                        JSONObject ack = new JSONObject();
                        ack.put("cmd", "text");
                        ack.put("ok", ok);
                        send(TYPE_ACK, 0, ack.toString().getBytes(StandardCharsets.UTF_8));
                    } catch (Throwable ignored) {
                    }
                }
            }
        } catch (Throwable t) {
            if (!closed.get()) Log.w(TAG, "command loop ended", t);
        } finally {
            shutdown();
            // app_process 没有 ActivityThread 退出流程，shutdown 后必须主动结束进程，
            // 否则 QUIT 只是停了采集，引擎会一直挂在后台。
            System.exit(0);
        }
    }

    private void launchHome() {
        if (displayId <= 0) return;
        String homeClass = resolveHomeActivityClass();
        if (homeClass == null) {
            log("home activity not found in package " + packageName);
            return;
        }
        runAm("start", "--display", String.valueOf(displayId), "-n", packageName + "/" + homeClass);
    }

    /**
     * 解析本包“虚拟屏桌面”Activity 的完整类名。
     * 不能用 packageName + ".VirtualHomeActivity" 直接拼：applicationId 带 flavor 后缀（如 .ws）时，
     * 与 Java 包名（namespace，固定 com.bbcast.tv）不一致，拼出来的类不存在，导致虚拟屏创建成功
     * 但桌面起不来、编码器无任何画面帧（网页一直停在“正在创建独立显示…”）。
     */
    private String resolveHomeActivityClass() {
        try {
            android.content.pm.PackageInfo info = context.getPackageManager()
                    .getPackageInfo(packageName, android.content.pm.PackageManager.GET_ACTIVITIES);
            if (info != null && info.activities != null) {
                for (android.content.pm.ActivityInfo ai : info.activities) {
                    if (ai != null && ai.name != null && ai.name.endsWith(".VirtualHomeActivity")) {
                        return ai.name;
                    }
                }
            }
        } catch (Throwable t) {
            log("resolve home activity failed: " + t);
        }
        return null;
    }

    private void runAm(String... args) {
        try {
            String[] cmd = new String[args.length + 1];
            cmd[0] = "/system/bin/am";
            System.arraycopy(args, 0, cmd, 1, args.length);
            java.lang.Process p = new ProcessBuilder(cmd).redirectErrorStream(true).start();
            if (!com.bbcast.tv.ProcWait.INSTANCE.await(p, 8000L)) {
                com.bbcast.tv.ProcWait.INSTANCE.destroyForcibly(p);
            } else {
                java.io.InputStream input = p.getInputStream();
                byte[] buf = new byte[2048];
                while (input.read(buf) > 0) {
                    // drain am output
                }
            }
        } catch (Throwable t) {
            log("am failed: " + t);
        }
    }

    private void send(int type, int flags, byte[] payload) {
        if (closed.get() || payload == null) return;
        try {
            synchronized (out) {
                out.writeByte(type);
                out.writeByte(flags);
                out.writeInt(payload.length);
                out.write(payload);
                out.flush();
            }
        } catch (Throwable t) {
            shutdown();
        }
    }

    private void log(String message) {
        Log.i(TAG, message);
        byte[] bytes = message.getBytes(StandardCharsets.UTF_8);
        if (bytes.length <= 2048) send(TYPE_LOG, 0, bytes);
    }

    private void keepInteractive() {
        if (displayId <= 0 || closed.get()) return;
        try {
            long now = SystemClock.uptimeMillis();
            if (now - lastInteractiveAt < 800) return;
            Object pm = context.getSystemService(Context.POWER_SERVICE);
            if (pm == null) return;
            if (wakeLock == null) {
                Method newWakeLock = pm.getClass().getMethod("newWakeLock", int.class, String.class, int.class);
                Object lock = newWakeLock.invoke(pm, SCREEN_BRIGHT_WAKE_LOCK | ACQUIRE_CAUSES_WAKEUP,
                        "BBVirtual:Display", displayId);
                if (lock != null) {
                    lock.getClass().getMethod("setReferenceCounted", boolean.class).invoke(lock, false);
                    wakeLock = lock;
                }
            }
            if (wakeLock != null) {
                wakeLock.getClass().getMethod("acquire", long.class).invoke(wakeLock, WAKE_LOCK_TIMEOUT_MS);
            }
            try {
                pm.getClass().getMethod("wakeUp", long.class, int.class, String.class, int.class)
                        .invoke(pm, now, WAKE_REASON_APPLICATION, "bbcast:virtual_display", displayId);
            } catch (Throwable ignored) {
            }
            lastInteractiveAt = now;
        } catch (Throwable t) {
            Log.w(TAG, "keepInteractive failed", t);
        }
    }

    private void shutdown() {
        if (!closed.compareAndSet(false, true)) return;
        try { keepAlive.shutdownNow(); } catch (Throwable ignored) {}
        try { if (display != null) display.release(); } catch (Throwable ignored) {}
        H264Encoder h = encoder;
        if (h != null) {
            try { h.close(); } catch (Throwable ignored) {}
        }
        try { if (wakeLock != null) wakeLock.getClass().getMethod("release").invoke(wakeLock); } catch (Throwable ignored) {}
        try { socket.close(); } catch (Throwable ignored) {}
        try { displayThread.quitSafely(); } catch (Throwable ignored) {}
        Log.i(TAG, "virtual display closed");
    }
}