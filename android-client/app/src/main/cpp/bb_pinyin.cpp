#include <jni.h>
#include <string.h>
#include <unistd.h>

#include "pinyinime.h"
#include "utf16char.h"

using namespace ime_pinyin;

// AOSP PinyinIME 引擎的 JNI 外壳（Pinyin.kt），只包装电视键盘用到的几个接口。

extern "C" JNIEXPORT jboolean JNICALL
Java_com_bbcast_tv_Pinyin_open(JNIEnv* env, jobject, jint fd, jlong offset, jlong length, jstring usrDict) {
    const char* usr = env->GetStringUTFChars(usrDict, nullptr);
    int dupFd = dup(fd);
    bool ok = im_open_decoder_fd(dupFd, offset, length, usr);
    close(dupFd);
    env->ReleaseStringUTFChars(usrDict, usr);
    return ok;
}

// 新的一次搜索：先清掉上次的结果，避免沿用旧的已选部分
extern "C" JNIEXPORT jint JNICALL
Java_com_bbcast_tv_Pinyin_search(JNIEnv* env, jobject, jstring pinyin) {
    const char* py = env->GetStringUTFChars(pinyin, nullptr);
    im_reset_search();
    size_t n = im_search(py, strlen(py));
    env->ReleaseStringUTFChars(pinyin, py);
    return (jint) n;
}

extern "C" JNIEXPORT jstring JNICALL
Java_com_bbcast_tv_Pinyin_candidate(JNIEnv* env, jobject, jint index) {
    char16 buf[256];
    if (!im_get_candidate(index, buf, 255)) return nullptr;
    return env->NewString((const jchar*) buf, (jsize) utf16_strlen(buf));
}

extern "C" JNIEXPORT jint JNICALL
Java_com_bbcast_tv_Pinyin_choose(JNIEnv*, jobject, jint index) {
    return (jint) im_choose(index);
}

extern "C" JNIEXPORT jint JNICALL
Java_com_bbcast_tv_Pinyin_cancelLastChoice(JNIEnv*, jobject) {
    return (jint) im_cancel_last_choice();
}

extern "C" JNIEXPORT jint JNICALL
Java_com_bbcast_tv_Pinyin_fixedLen(JNIEnv*, jobject) {
    return (jint) im_get_fixed_len();
}

// 拼音切分：返回 L+1 个起始位置（L 个音节，最后一个是末尾之后的位置）
extern "C" JNIEXPORT jintArray JNICALL
Java_com_bbcast_tv_Pinyin_splStart(JNIEnv* env, jobject) {
    const uint16* start = nullptr;
    size_t n = im_get_spl_start_pos(start);
    jintArray result = env->NewIntArray((jsize) (n + 1));
    jint* out = env->GetIntArrayElements(result, nullptr);
    for (size_t i = 0; i <= n; i++) out[i] = start[i];
    env->ReleaseIntArrayElements(result, out, 0);
    return result;
}
