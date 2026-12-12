# 插件发现

## 官方维护的
核心插件在`https://frostagent.guaitech.org/core/memory`;

官方维护的插件在形如`https://frostagent.guaitech.org/x/mcp-templates`的位置；

## 社区维护的

社区插件可以在：
- 自己托管
- GitHub 等平台
- npm
- 本地

这些途径被加载进 FrostAgent。

推荐为自己的 GitHub 仓库添加 Topic：`frostagent-plugin`，方便后续插件市场类插件索引。

## 安装器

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
或者
```
<meta
  name="frostagent-plugin"
  content="frostagent.guaitech.org/core/memory npm @frostagent/plugin-memory"
>
```