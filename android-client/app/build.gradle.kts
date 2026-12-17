import java.util.Properties

plugins {
    id("com.android.application")
}

// 签名密钥放在仓库外，侧载升级必须一直用同一把（见 README“签名密钥”）。
// 用 Gradle 属性 bbcast.keystore 指向 keystore.properties（写在 ~/.gradle/gradle.properties）；
// 没有设置时 Release 包回退仓库内 ci-debug.keystore 签名（与 CI 一致，可覆盖安装）
val keystore = providers.gradleProperty("bbcast.keystore").orNull?.let { path ->
    Properties().apply { file(path).inputStream().use { load(it) } }
}

android {
    namespace = "com.bbcast.tv"
    compileSdk = 36

    defaultConfig {
        applicationId = "com.bbcast.tv"
        minSdk = 23
        targetSdk = 35
        // 版本由打包注入：-Pbbcast.version=1.0.0（工作流取 tag 去 v）；未注入用默认值
        val appVersion = (providers.gradleProperty("bbcast.version").orNull ?: "1.0.0").trim().removePrefix("v")
        versionCode = appVersion.split(".").let { p ->
            (p.getOrNull(0)?.toIntOrNull() ?: 1) * 10000 + (p.getOrNull(1)?.toIntOrNull() ?: 0) * 100 + (p.getOrNull(2)?.toIntOrNull() ?: 0)
        }
        versionName = appVersion
        // 客户端升级不再由 APK 自己联网检查：服务端「设备管理 › 升级客户端」把 <data>/client-apk 里的包推下来安装
        // 服务端默认地址与默认公钥（CA 证书 base64）。由 GitHub Actions Secrets 打包时注入：
        //   -Pbbcast.serverDomain="$SERVER_DOMAIN" -Pbbcast.serverPubKey="$SERVER_PUBKEY"
        // 未注入时为空（首次运行需在“接入设备”里手动填写地址）。
        // 去掉注入值里的换行/制表符：base64 常被折行，直接塞进 BuildConfig.java 会造成 "unclosed string literal"
        val serverDomain = (providers.gradleProperty("bbcast.serverDomain").orNull ?: "").trim().replace("\n", "").replace("\r", "").replace("\t", "")
        val serverPubkey = (providers.gradleProperty("bbcast.serverPubKey").orNull ?: "").trim().replace("\n", "").replace("\r", "").replace("\t", "")
        buildConfigField("String", "SERVER_DOMAIN", "\"$serverDomain\"")
        buildConfigField("String", "SERVER_PUBKEY", "\"$serverPubkey\"")
    }

    buildFeatures { buildConfig = true }

    // 传输能力 flavor：同一份源码产出两个客户端
    //   full   —— 保留 WebRTC(DataChannel) 传输，功能与现网客户端一致
    //   wsonly —— 仅 WS 中继传输：不引入 WebRTC 依赖、不含 libjingle 原生库，安装包更小
    // 两者共享全部业务代码；差异仅在 rtc 包(src/full 真实现 / src/wsonly 空桩)与一条依赖。
    flavorDimensions += "transport"
    productFlavors {
        create("full") {
            dimension = "transport"
            buildConfigField("String", "TRANSPORT", "\"full\"")
        }
        create("wsonly") {
            dimension = "transport"
            // 与全量客户端使用同一 applicationId(=namespace com.bbcast.tv)，即“不带 RTC 的同一个 App”：
            // 虚拟屏/推送安装/无障碍/定位等按“包”授权的系统能力无需重新授权，行为与全量客户端一致。
            // 注意：因此 wsonly 与 full 不能装在同一台设备（同一包名，二选一）。
            // versionName 加 -ws 仅用于产物/版本展示区分，不影响 applicationId。
            versionNameSuffix = "-ws"
            buildConfigField("String", "TRANSPORT", "\"ws\"")
        }
    }

    // WebRTC 原生库随 Stream 的 libwebrtc 一起打包（含 arm64-v8a/armeabi-v7a/x86_64），
    // 继续只产出一个 universal APK，避免不同 ABI 包内容不一致。
    if (keystore != null) {
        signingConfigs {
            create("release") {
                storeFile = file(keystore.getProperty("storeFile"))
                storePassword = keystore.getProperty("password")
                keyAlias = "bbcast"
                keyPassword = keystore.getProperty("password")
            }
        }
    }

    // CI 每次 runner 都是干净的，默认 debug key 每次重新生成，导致新包无法覆盖旧包
    // （INSTALL_FAILED_UPDATE_INCOMPATIBLE）。仓库内固定一把仅用于 debug 的签名钥匙，
    // 让 GitHub Actions 的连续构建可以互相覆盖安装。CI 的 Release 包也用这把钥匙签名，
    // 与此前 Debug 包同签名，旧包可直接覆盖升级；本地配了正式 key 时优先正式 key。
    val ciDebugKeystore = rootProject.file("ci-debug.keystore")
    if (ciDebugKeystore.exists()) {
        signingConfigs {
            create("ciDebug") {
                storeFile = ciDebugKeystore
                storePassword = "android"
                keyAlias = "bbcast"
                keyPassword = "android"
            }
        }
    }

    buildTypes {
        // CI 出 Release 包（debuggable=false，R8 混淆真正生效）；debug 也开 R8 裁剪，
        // 避免本地调试包与发布包类构成差异过大。
        debug {
            if (ciDebugKeystore.exists()) signingConfig = signingConfigs.getByName("ciDebug")
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
        release {
            // 正式 key 优先；CI 无正式 key 时用 ci-debug.keystore，与旧 Debug 包同签名可覆盖安装
            if (keystore != null) signingConfig = signingConfigs.getByName("release")
            else if (ciDebugKeystore.exists()) signingConfig = signingConfigs.getByName("ciDebug")
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
    }

    // BouncyCastle 只用到 Ed25519 轻量 API，pqc/x509 的查表资源（约 1.1MB）全部用不到。
    packaging {
        resources {
            excludes += setOf(
                "org/bouncycastle/**",
                "META-INF/versions/**",
                "META-INF/*.kotlin_module"
            )
        }
    }

    // NewApi fatal：高于 minSdk(23) 的平台 API 未做 SDK 守卫直接让构建失败，
    // 拦 longVersionCode(API28) 这类低版本真机崩溃在打包前。只查 NewApi，
    // 不让其他 lint 存量问题挡发布；已有守卫调用 lint 能识别，不需逐个标注。
    lint {
        checkOnly += "NewApi"
        fatal += "NewApi"
        abortOnError = true
        checkReleaseBuilds = true
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}

dependencies {
    implementation("com.squareup.okhttp3:okhttp:4.12.0")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.11.0")
    implementation("dev.mobile:dadb:2.0.0")
    implementation("com.google.zxing:core:3.5.4")
    implementation("org.bouncycastle:bcprov-jdk18on:1.78.1")
    // WebRTC DataChannel 传输（与 DD-Remote 相同的 libwebrtc 版本，内含 org.webrtc.*）
    // 只打进 full flavor；wsonly 不引入，因此该变体 APK 内不会有 libjingle_peerconnection_so.so
    add("fullImplementation", "io.getstream:stream-video-webrtc-android:145.19.0")
    testImplementation("junit:junit:4.13.2")
    // 安卓自带的 org.json 在 JVM 单元测试里是空壳，测试用真实实现
    testImplementation("org.json:json:20260814")
}
