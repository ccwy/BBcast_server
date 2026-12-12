package com.bbcast.tv

import android.app.Application
import android.content.Context

class App : Application() {
    override fun onCreate() {
        super.onCreate()
        ctx = this
        Diag.init(this)
        // 各模块初始化互相隔离：单个数据文件损坏不能让整个客户端启动闪退循环
        for ((name, init) in listOf<Pair<String, () -> Unit>>(
            "Auth" to { Auth.init(this) },
            "Pushes" to { Pushes.init(this) },
            "Remote" to { Remote.init(this) },
        )) {
            try {
                init()
            } catch (e: Exception) {
                Diag.log("[启动] $name 初始化失败（已隔离，继续启动）：${e.javaClass.simpleName}: ${e.message}")
            }
        }
    }

    companion object {
        /** 按电视系统语言生成文字（日志、没有界面的代码）；系统语言变了它的资源也跟着变 */
        lateinit var ctx: Context
            private set
    }
}
