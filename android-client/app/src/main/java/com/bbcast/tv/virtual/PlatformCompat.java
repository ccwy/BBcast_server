// SPDX-FileCopyrightText: 2026 ybblab
// SPDX-License-Identifier: Apache-2.0

package com.bbcast.tv.virtual;

import android.hardware.display.DisplayManager;
import android.os.Build;

/** Framework virtual display flags and capability checks across Android 13+. */
final class PlatformCompat {
    private static final int OWN_CONTENT_ONLY = 1 << 3;
    private static final int SUPPORTS_TOUCH = 1 << 6;
    private static final int DESTROY_CONTENT_ON_REMOVAL = 1 << 8;
    private static final int TRUSTED = 1 << 10;
    private static final int OWN_DISPLAY_GROUP = 1 << 11;
    private static final int ALWAYS_UNLOCKED = 1 << 12;
    private static final int OWN_FOCUS = 1 << 14;
    private static final int STEAL_TOP_FOCUS_DISABLED = 1 << 16;

    static final String INPUT_INJECTION_DENIED = "INPUT_INJECTION_DENIED: enable USB debugging (security settings) or disable permission monitoring, then restart wireless debugging.";

    private PlatformCompat() {}

    static boolean hasOwnDisplayFocus(int sdk) {
        return sdk >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE;
    }

    /**
     * @param ownFocus 是否让虚拟屏拥有独立输入焦点。Android 14 只有 OWN_FOCUS 才能把按键/文字
     *                 事件路由到虚拟屏；关掉它会加 STEAL_TOP_FOCUS_DISABLED，虚拟屏永远拿不到焦点。
     *                 这里不使用系统输入法，但仍必须打开 ownFocus。
     */
    static int virtualDisplayFlags(int sdk, boolean ownFocus) {
        // OWN_CONTENT_ONLY blocks physical-screen mirroring; DESTROY_CONTENT_ON_REMOVAL keeps tasks from moving to display 0.
        int flags = DisplayManager.VIRTUAL_DISPLAY_FLAG_PUBLIC | OWN_CONTENT_ONLY | SUPPORTS_TOUCH | DESTROY_CONTENT_ON_REMOVAL;
        if (sdk >= Build.VERSION_CODES.TIRAMISU) {
            flags |= TRUSTED | OWN_DISPLAY_GROUP | ALWAYS_UNLOCKED;
        }
        if (hasOwnDisplayFocus(sdk)) {
            flags |= OWN_FOCUS;
            // Android only binds an IME to the globally focused display；不启用 OWN_FOCUS 时
            // 必须显式禁止抢焦点，否则系统会把虚拟屏当成“抢焦点”的异常显示。我们需要焦点来注入文字。
            if (!ownFocus) flags |= STEAL_TOP_FOCUS_DISABLED;
        }
        return flags;
    }
}
