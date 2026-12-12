# 插件发现
核心插件在`https://frostagent.guaitech.org/core/memory`;

官方维护的插件在形如`https://frostagent.guaitech.org/x/mcp-templates`的位置；

社区插件要么自己托管，要么放在GitHub上。

例如用户输入：
`https://frostagent.guaitech.org/x/mcp-templates`

FrostAgent 安装器发起：

```
GET /x/mcp-templates?fa-get=1
```

服务器返回：
```
<head>
  <meta
    name="frostagent-plugin"
    content="frostagent.guaitech.org/x/mcp-templates git https://github.com/FrostAI/frostagent_plugin_mcp_templates"
  >
</head>
```