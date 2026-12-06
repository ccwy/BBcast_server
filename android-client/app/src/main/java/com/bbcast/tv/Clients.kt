package com.bbcast.tv

/**
 * 中心化后设备不再托管网页，网页连接由中心服务端负责。
 * 此对象仅为兼容旧的调用点（状态、日志、设置页）保留空实现。
 */
object Clients {
    val count: Int get() = 0

    fun names(): List<String> = emptyList()

    fun online(token: String): Boolean = false

    fun broadcast() {}

    fun disconnect(token: String) {}
}
