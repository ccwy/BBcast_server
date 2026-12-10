// SPDX-FileCopyrightText: 2026 ybblab
// SPDX-License-Identifier: Apache-2.0

package com.bbcast.tv.virtual;

import android.content.AttributionSource;
import android.content.Context;
import android.content.ContextWrapper;
import android.content.pm.PackageManager;
import android.os.Build;
import android.os.Process;
import android.util.Log;

import java.lang.reflect.Field;

/**
 * Wraps the system context as {@code com.android.shell} (uid 2000) so platform services
 * such as DisplayManager, PowerManager, and ClipboardManager attribute calls to the shell user.
 */
final class ShellContext extends ContextWrapper {
    private static final String TAG = "BBVirtualShellContext";
    private static final String SHELL_PACKAGE = "com.android.shell";
    private static final int SHELL_UID = 2000;
    private static final String ATTRIBUTION_TAG = "dd-remote-engine";

    private ShellContext(Context base) {
        super(base);
    }

    static Context create() {
        int uid = Process.myUid();
        if (uid != SHELL_UID) {
            throw new IllegalStateException("unsupported engine uid=" + uid);
        }
        Context system = null;
        try {
            Class<?> activityThread = Class.forName("android.app.ActivityThread");
            Object thread = null;
            try {
                thread = activityThread.getDeclaredMethod("currentActivityThread").invoke(null);
            } catch (Throwable ignored) {
            }
            if (thread == null) {
                thread = activityThread.getDeclaredMethod("systemMain").invoke(null);
            }
            system = (Context) activityThread.getDeclaredMethod("getSystemContext").invoke(thread);
        } catch (Throwable ignored) {
            system = null;
        }
        if (system == null) {
            throw new IllegalStateException("system context unavailable");
        }
        Context base;
        try {
            base = system.createPackageContext(SHELL_PACKAGE, Context.CONTEXT_IGNORE_SECURITY);
        } catch (Throwable ignored) {
            base = system;
        }
        return new ShellContext(base);
    }

    @Override
    public String getPackageName() {
        return SHELL_PACKAGE;
    }

    @Override
    public String getOpPackageName() {
        return SHELL_PACKAGE;
    }

    public String getBasePackageName() {
        return SHELL_PACKAGE;
    }

    @Override
    public Context getApplicationContext() {
        return this;
    }

    @Override
    public int getDeviceId() {
        return Context.DEVICE_ID_DEFAULT;
    }

    @Override
    public Context createPackageContext(String packageName, int flags) throws PackageManager.NameNotFoundException {
        if (SHELL_PACKAGE.equals(packageName)) {
            return this;
        }
        return super.createPackageContext(packageName, flags);
    }

    @Override
    public AttributionSource getAttributionSource() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            return new AttributionSource.Builder(SHELL_UID)
                    .setPackageName(SHELL_PACKAGE)
                    .setAttributionTag(ATTRIBUTION_TAG)
                    .build();
        }
        return super.getAttributionSource();
    }

    @Override
    public Object getSystemService(String name) {
        Object service = super.getSystemService(name);
        if (service == null) {
            return null;
        }
        Class<?> cls = service.getClass();
        while (cls != null) {
            try {
                Field contextField = cls.getDeclaredField("mContext");
                contextField.setAccessible(true);
                contextField.set(service, this);
                return service;
            } catch (NoSuchFieldException e) {
                cls = cls.getSuperclass();
            } catch (Throwable t) {
                Log.w(TAG, "getSystemService(" + name + ") context patch failed");
                return service;
            }
        }
        return service;
    }
}
