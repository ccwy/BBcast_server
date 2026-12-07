// AOSP 引擎依赖平台内部的 cutils/log.h，NDK 里没有，用 NDK 日志接口替代
#pragma once
#include <android/log.h>
#define ALOGD(...) __android_log_print(ANDROID_LOG_DEBUG, "bbpinyin", __VA_ARGS__)
#define ALOGE(...) __android_log_print(ANDROID_LOG_ERROR, "bbpinyin", __VA_ARGS__)
