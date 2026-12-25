wx.request({url:"https://shop.example.test/api/cart",method:"GET"});
var list="/shop/api/list";wx.cloud.callFunction({name:"shopCart"});
var same="https://api.example.test/v1/order";
