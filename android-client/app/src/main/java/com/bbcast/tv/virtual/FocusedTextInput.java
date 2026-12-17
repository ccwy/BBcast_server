// SPDX-FileCopyrightText: 2026 BB Cast contributors
// SPDX-License-Identifier: Apache-2.0
//
// Shell-side text injection for the virtual display, following DD-Remote's FocusedTextInput.
// The engine already runs as the shell user, so it can create a short-lived UiAutomation
// connection and write through the focused editor's ACTION_SET_TEXT. This needs neither a
// globally selected IME nor a visible soft keyboard, and it supports any Unicode text.

package com.bbcast.tv.virtual;

import android.os.Build;
import android.os.Bundle;
import android.os.Looper;
import android.os.SystemClock;
import android.util.Log;
import android.util.SparseArray;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.accessibility.AccessibilityWindowInfo;

import java.lang.reflect.Method;
import java.util.List;

/** Writes only to the input-focused editor on this engine's virtual display. */
final class FocusedTextInput {
    private static final String TAG = "BBVirtualText";
    private static final int FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES = 2;
    private static final int FLAG_RETRIEVE_INTERACTIVE_WINDOWS = 2;

    private FocusedTextInput() {}

    static boolean insert(int displayId, String text) {
        if (displayId <= 0 || text == null || text.isEmpty()) return false;
        // AccessibilityWindowInfo#getDisplayId is API 30+.
        if (Build.VERSION.SDK_INT < 30) return false;
        Object automation = null;
        boolean connected = false;
        try {
            Class<?> connectionType = Class.forName("android.app.IUiAutomationConnection");
            Object connection = Class.forName("android.app.UiAutomationConnection")
                    .getConstructor().newInstance();
            automation = Class.forName("android.app.UiAutomation")
                    .getConstructor(Looper.class, connectionType)
                    .newInstance(Looper.getMainLooper(), connection);
            Method connect = automation.getClass().getMethod("connect", int.class);
            connect.invoke(automation, FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES);
            connected = true;

            // Ask for windows on all displays; getWindowsOnAllDisplays is @SystemApi.
            Object info = automation.getClass().getMethod("getServiceInfo").invoke(automation);
            java.lang.reflect.Field flags = info.getClass().getField("flags");
            flags.setInt(info, flags.getInt(info) | FLAG_RETRIEVE_INTERACTIVE_WINDOWS);
            automation.getClass().getMethod("setServiceInfo", info.getClass()).invoke(automation, info);

            long deadline = SystemClock.uptimeMillis() + 450;
            do {
                AccessibilityNodeInfo editor = findFocusedEditor(automation, displayId);
                if (editor != null && editor.refresh() && editor.isFocused()
                        && editor.isEditable() && editor.isEnabled()) {
                    return setText(editor, text);
                }
                SystemClock.sleep(35);
            } while (SystemClock.uptimeMillis() < deadline);
        } catch (Throwable error) {
            Log.w(TAG, "could not reach virtual display editor", error);
        } finally {
            if (connected) {
                try {
                    automation.getClass().getMethod("destroy").invoke(automation);
                } catch (Throwable ignored) {
                }
            }
        }
        return false;
    }

    @SuppressWarnings("unchecked")
    private static AccessibilityNodeInfo findFocusedEditor(Object automation, int displayId) {
        try {
            Method all = automation.getClass().getMethod("getWindowsOnAllDisplays");
            Object raw = all.invoke(automation);
            if (!(raw instanceof SparseArray)) return null;
            List<AccessibilityWindowInfo> windows = (List<AccessibilityWindowInfo>) ((SparseArray<?>) raw).get(displayId);
            if (windows == null) return null;
            for (AccessibilityWindowInfo window : windows) {
                if ((Build.VERSION.SDK_INT >= 30 && window.getDisplayId() != displayId) || !window.isFocused()
                        || window.getType() != AccessibilityWindowInfo.TYPE_APPLICATION) continue;
                AccessibilityNodeInfo root = window.getRoot();
                if (root == null) continue;
                AccessibilityNodeInfo focused = root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT);
                if (focused != null) return focused;
            }
        } catch (Throwable error) {
            Log.w(TAG, "window scan failed", error);
        }
        return null;
    }

    /** Replaces the current editor content. The web input box sends the intended full value. */
    private static boolean setText(AccessibilityNodeInfo editor, String text) {
        try {
            if (editor.isPassword()) return false;
            if (!editor.getActionList().contains(AccessibilityNodeInfo.AccessibilityAction.ACTION_SET_TEXT)) {
                return false;
            }
            Bundle args = new Bundle();
            args.putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, text);
            if (!editor.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)) return false;
            editor.refresh();
            CharSequence now = editor.getText();
            return now == null || text.contentEquals(now);
        } catch (Throwable error) {
            Log.w(TAG, "ACTION_SET_TEXT failed", error);
            return false;
        }
    }
}
