# 保留行号，R8 后崩溃堆栈仍能定位到源码行
-keepattributes SourceFile,LineNumberTable
-renamesourcefileattribute SourceFile

# BouncyCastle 只用 Ed25519 轻量 API，JCA/JNDI/Conscrypt 的可选集成不参与打包
-dontwarn org.bouncycastle.**
-dontwarn javax.naming.**
-dontwarn org.conscrypt.**
-dontwarn org.slf4j.**

# dadb/okhttp 的可选 TLS 实现不在这条链路上
-dontwarn org.bouncycastle.jsse.**
-dontwarn org.bouncycastle.jsse.provider.**

# ADB 安装连接反射建 DadbImpl（设无写超时）并反射 closeConnection 强关，
# R8 不能改名或裁掉构造器/方法
-keep class dadb.DadbImpl { *; }

# 虚拟屏引擎由 app_process 以类名启动，R8 不能改名或裁掉
-keep class com.bbcast.tv.virtual.** { *; }
-keepclassmembers class com.bbcast.tv.virtual.** { *; }

# WebRTC 原生库通过 JNI 反查 Java 类/字段名，R8 不能改名或裁掉
-keep class org.webrtc.** { *; }
-dontwarn org.webrtc.**
-keep class com.bbcast.tv.rtc.** { *; }

# WebRTC 原生库在 JNI_OnLoad 里用 FindClass 反查 jni_zero 的初始化类；
# 这些类在 Java 侧没有直接引用，R8 默认会把它们裁掉，导致 native 初始化直接 abort。
-keep class org.jni_zero.** { *; }
-keepclassmembers class org.jni_zero.** { *; }

# 无线配对 JNI：libadb.so 按类名/方法名反查 PairingContext 的 external 方法，
# Release 混淆改名会导致 UnsatisfiedLinkError（此前 Debug 包 debuggable 不混淆才没暴露）
-keep class moe.shizuku.manager.adb.** { *; }
-keepclassmembers class moe.shizuku.manager.adb.** { *; }
